package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Errors of the agent mailbox (docs/spec/08-agent-mailbox.md).
var (
	ErrMailboxStopped       = errors.New("store: mailbox is stopped")
	ErrMailboxKeyReused     = errors.New("store: idempotency key was used for a different letter")
	ErrMailboxConversation  = errors.New("store: conversation does not belong to this pair")
	ErrMailboxHopLimit      = errors.New("store: conversation reached its letter limit")
	ErrMailboxRateLimit     = errors.New("store: sender reached its letter rate")
	ErrMailboxDayLimit      = errors.New("store: sender reached its letters of 24 hours")
	ErrMailboxOpenLimit     = errors.New("store: too many unanswered requests")
	ErrMailboxNotReceived   = errors.New("store: letter has not been received yet")
	ErrMailboxNotRepliable  = errors.New("store: only requests take a reply")
	ErrMailboxReplied       = errors.New("store: letter already has a different reply")
	ErrMailboxClosed        = errors.New("store: letter is expired or cancelled")
	ErrMailboxNotAsking     = errors.New("store: recipient has not asked anything")
	ErrMailboxAgentKeyTaken = errors.New("store: agent already has an active key")
)

// mailboxSchemaSQL implements docs/spec/08-agent-mailbox.md §7. The final reply lives in the row of
// its request, so a request cannot have two. What the two sides write before it is in mbx_messages.
//
// A binary from before mbx_messages may run on the same file. So a request that waits for an answer
// is not a new state, but a received one without a lease, which that binary leaves alone.
const mailboxSchemaSQL = `
CREATE TABLE IF NOT EXISTS mbx_letters (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    letter_id TEXT NOT NULL UNIQUE,
    conversation_id TEXT NOT NULL,
    sender TEXT NOT NULL,
    recipient TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('request', 'notice')),
    subject TEXT NOT NULL,
    body TEXT NOT NULL,
    idem_key TEXT,
    state TEXT NOT NULL CHECK (state IN ('waiting', 'received', 'replied', 'expired', 'cancelled')),
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    received_at INTEGER,
    lease_until INTEGER,
    returns INTEGER NOT NULL DEFAULT 0,
    closed_at INTEGER,
    reply_outcome TEXT NOT NULL DEFAULT '',
    reply_body TEXT NOT NULL DEFAULT '',
    replied_at INTEGER,
    reply_read_at INTEGER,
    CHECK (sender <> recipient),
    CHECK ((state = 'replied') = (replied_at IS NOT NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS mbx_letters_idem ON mbx_letters(sender, idem_key) WHERE idem_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS mbx_letters_by_conversation ON mbx_letters(conversation_id);
CREATE INDEX IF NOT EXISTS mbx_letters_by_time ON mbx_letters(created_at);
CREATE INDEX IF NOT EXISTS mbx_letters_active ON mbx_letters(recipient, state) WHERE state IN ('waiting', 'received');
CREATE INDEX IF NOT EXISTS mbx_letters_unread_reply ON mbx_letters(sender) WHERE state = 'replied' AND reply_read_at IS NULL;

CREATE TABLE IF NOT EXISTS mbx_messages (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    letter_id TEXT NOT NULL,
    conversation_id TEXT NOT NULL,
    author TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('progress', 'question', 'answer')),
    body TEXT NOT NULL,
    at INTEGER NOT NULL,
    read_at INTEGER
);
CREATE INDEX IF NOT EXISTS mbx_messages_by_letter ON mbx_messages(letter_id, seq);
CREATE INDEX IF NOT EXISTS mbx_messages_by_conversation ON mbx_messages(conversation_id);
CREATE INDEX IF NOT EXISTS mbx_messages_by_time ON mbx_messages(author, at);
CREATE INDEX IF NOT EXISTS mbx_messages_unread ON mbx_messages(letter_id) WHERE read_at IS NULL AND kind <> 'progress';

CREATE TABLE IF NOT EXISTS mbx_events (
    recipient TEXT NOT NULL,
    cursor INTEGER NOT NULL,
    event_id TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL CHECK (name IN ('letter.received', 'letter.replied')),
    letter_id TEXT NOT NULL,
    conversation_id TEXT NOT NULL,
    sender TEXT NOT NULL,
    kind TEXT NOT NULL,
    at INTEGER NOT NULL,
    PRIMARY KEY (recipient, cursor)
);
CREATE INDEX IF NOT EXISTS mbx_events_by_time ON mbx_events(at);

CREATE TABLE IF NOT EXISTS mbx_positions (
    recipient TEXT PRIMARY KEY,
    last_cursor INTEGER NOT NULL,
    trimmed_cursor INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS mbx_agent_keys (
    key_hash TEXT PRIMARY KEY,
    key_id TEXT NOT NULL UNIQUE,
    agent TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS mbx_agent_keys_active ON mbx_agent_keys(agent) WHERE revoked = 0;

CREATE TABLE IF NOT EXISTS mbx_stop (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    stopped_at INTEGER NOT NULL
);
`

// MailboxLetter is one letter, with its reply when it has one.
type MailboxLetter struct {
	LetterID       string
	ConversationID string
	Sender         string // decided by the gateway from the credentials, never self-declared
	Recipient      string
	Kind           string // request | notice
	Subject        string
	Body           string
	State          string // waiting | received | replied | expired | cancelled
	CreatedAt      time.Time
	ExpiresAt      time.Time
	ReceivedAt     time.Time // zero until the recipient took it
	LeaseUntil     time.Time // zero unless a request is being worked on
	Returns        int       // how often it went back to waiting
	ClosedAt       time.Time
	Hop            int // position within the conversation, replies included
	ReplyOutcome   string
	ReplyBody      string
	RepliedAt      time.Time
	ReplyReadAt    time.Time
	Messages       []MailboxMessage // only where a single letter is returned
}

// MailboxMessage is something written on a request between the letter and its final reply.
type MailboxMessage struct {
	Seq    int64
	Author string
	Kind   string // progress | question (from the recipient) | answer (from the sender)
	Body   string
	At     time.Time
	ReadAt time.Time // zero until the other side took it; unused for progress
}

// MailboxEvent is one entry of a recipient's "something is new" log. It has the fields of an MCP
// event and never carries a subject or a body.
type MailboxEvent struct {
	Recipient      string
	Cursor         int64
	EventID        string // fixed by what happened, so a repeat is recognizable
	Name           string // letter.received | letter.replied
	LetterID       string
	ConversationID string
	Sender         string
	Kind           string // request | notice | reply | question | answer
	At             time.Time
}

// MailboxDraft is a validated letter that has not been stored yet.
type MailboxDraft struct {
	Sender         string
	Recipient      string
	Kind           string
	Subject        string
	Body           string
	ConversationID string // empty starts a new conversation
	IdemKey        string // empty: an identical letter that is still open counts as the same one
	ExpiresAt      time.Time
}

// MailboxLimits stops runaway conversations.
type MailboxLimits struct {
	Lease           time.Duration // a received request without a reply goes back after this
	MaxReturns      int           // the return that expires a letter instead
	PerConversation int           // letters, replies included
	PerHour         int           // per sender, replies included
	PerDay          int
	OpenPerPair     int // unanswered requests between two agents, both directions
}

// MailboxCheck is what an unattended check may see.
type MailboxCheck struct {
	Stopped   bool
	Letters   int            // waiting for this agent
	Replies   int            // unread replies to, and questions about, this agent's requests
	BySender  map[string]int // both of the above
	Cursor    int64          // newest position in the event log
	Truncated bool           // events after the asked position have been deleted
	NewEvents int            // events after the asked position
}

// MailboxAgentKey is the credential of one outside agent.
type MailboxAgentKey struct {
	KeyHash   string
	KeyID     string
	Agent     string
	CreatedAt time.Time
}

const mailboxLetterColumns = `l.letter_id, l.conversation_id, l.sender, l.recipient, l.kind, l.subject, l.body,
	l.state, l.created_at, l.expires_at, l.received_at, l.lease_until, l.returns, l.closed_at,
	l.reply_outcome, l.reply_body, l.replied_at, l.reply_read_at,
	(SELECT COUNT(*) + COUNT(p.replied_at) FROM mbx_letters p
	 WHERE p.conversation_id = l.conversation_id AND p.seq < l.seq) +
	(SELECT COUNT(*) FROM mbx_messages m JOIN mbx_letters p ON p.letter_id = m.letter_id
	 WHERE m.conversation_id = l.conversation_id AND m.kind <> 'progress' AND p.seq < l.seq) + 1`

const unreadQuestionSQL = `SELECT 1 FROM mbx_messages m WHERE m.letter_id = l.letter_id AND m.kind = 'question' AND m.read_at IS NULL`

// asksSQL holds for a request whose recipient waits for an answer.
const asksSQL = `(l.state = 'received' AND l.kind = 'request' AND l.lease_until IS NULL)`

func scanMailboxLetter(scan func(...any) error) (MailboxLetter, error) {
	var l MailboxLetter
	var created, expires int64
	var received, lease, closed, replied, read sql.NullInt64
	if err := scan(&l.LetterID, &l.ConversationID, &l.Sender, &l.Recipient, &l.Kind, &l.Subject, &l.Body,
		&l.State, &created, &expires, &received, &lease, &l.Returns, &closed,
		&l.ReplyOutcome, &l.ReplyBody, &replied, &read, &l.Hop); err != nil {
		return MailboxLetter{}, err
	}
	l.CreatedAt, l.ExpiresAt = time.Unix(created, 0), time.Unix(expires, 0)
	for _, f := range []struct {
		from sql.NullInt64
		to   *time.Time
	}{{received, &l.ReceivedAt}, {lease, &l.LeaseUntil}, {closed, &l.ClosedAt}, {replied, &l.RepliedAt}, {read, &l.ReplyReadAt}} {
		if f.from.Valid {
			*f.to = time.Unix(f.from.Int64, 0)
		}
	}
	return l, nil
}

func getMailboxLetterTx(ctx context.Context, tx *sql.Tx, id string) (MailboxLetter, error) {
	l, err := scanMailboxLetter(tx.QueryRowContext(ctx,
		`SELECT `+mailboxLetterColumns+` FROM mbx_letters l WHERE l.letter_id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxLetter{}, ErrNotFound
	}
	if err == nil {
		l.Messages, err = queryMailboxMessages(ctx, tx, id)
	}
	return l, err
}

type sqlQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryMailboxMessages(ctx context.Context, q sqlQueryer, letterID string) ([]MailboxMessage, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT seq, author, kind, body, at, read_at FROM mbx_messages WHERE letter_id = ? ORDER BY seq`, letterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxMessage
	for rows.Next() {
		var m MailboxMessage
		var at int64
		var read sql.NullInt64
		if err := rows.Scan(&m.Seq, &m.Author, &m.Kind, &m.Body, &at, &read); err != nil {
			return nil, err
		}
		m.At = time.Unix(at, 0)
		if read.Valid {
			m.ReadAt = time.Unix(read.Int64, 0)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func addMailboxMessageTx(ctx context.Context, tx *sql.Tx, l MailboxLetter, author, kind, body string, ts int64) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`INSERT INTO mbx_messages (letter_id, conversation_id, author, kind, body, at) VALUES (?, ?, ?, ?, ?, ?)`,
		l.LetterID, l.ConversationID, author, kind, body, ts)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func readMailboxMessagesTx(ctx context.Context, tx *sql.Tx, letterID, kind string, ts int64) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE mbx_messages SET read_at = ? WHERE letter_id = ? AND kind = ? AND read_at IS NULL`, ts, letterID, kind)
	return err
}

func queryMailboxLetters(ctx context.Context, q sqlQueryer, tail string, args ...any) ([]MailboxLetter, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+mailboxLetterColumns+` FROM mbx_letters l `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxLetter
	for rows.Next() {
		l, err := scanMailboxLetter(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func mailboxID(prefix string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("mailbox id: %w", err)
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

func mailboxStoppedTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mbx_stop`).Scan(&n)
	return n > 0, err
}

func requireMailboxRunningTx(ctx context.Context, tx *sql.Tx) error {
	stopped, err := mailboxStoppedTx(ctx, tx)
	if err == nil && stopped {
		err = ErrMailboxStopped
	}
	return err
}

// settleMailboxTx applies what time alone has changed: leases that ran out and letters past their
// expiry. It returns the letters given up because the recipient kept dropping them, and writes
// nothing when nothing is due.
func settleMailboxTx(ctx context.Context, tx *sql.Tx, now time.Time, maxReturns int) (abandoned []MailboxLetter, changed bool, err error) {
	ts := now.Unix()
	due, err := queryMailboxLetters(ctx, tx, `WHERE
		(l.state = 'waiting' AND l.expires_at <= ?) OR
		(l.state = 'received' AND l.kind = 'request' AND (l.expires_at <= ? OR l.lease_until <= ?))
		ORDER BY l.seq`, ts, ts, ts)
	if err != nil {
		return nil, false, err
	}
	for _, l := range due {
		returns := l.Returns
		if l.State == "received" && !l.LeaseUntil.IsZero() && l.LeaseUntil.Unix() <= ts {
			returns++
		}
		dropped := returns > l.Returns && returns >= maxReturns
		if dropped || l.ExpiresAt.Unix() <= ts {
			_, err = tx.ExecContext(ctx,
				`UPDATE mbx_letters SET state = 'expired', returns = ?, lease_until = NULL, closed_at = ? WHERE letter_id = ?`,
				returns, ts, l.LetterID)
		} else {
			_, err = tx.ExecContext(ctx,
				`UPDATE mbx_letters SET state = 'waiting', returns = ?, lease_until = NULL WHERE letter_id = ?`,
				returns, l.LetterID)
			if err == nil { // it is new again, so whoever wakes the recipient must do it again
				_, err = appendMailboxEventTx(ctx, tx, MailboxEvent{
					Recipient: l.Recipient, Name: "letter.received", LetterID: l.LetterID, ConversationID: l.ConversationID,
					Sender: l.Sender, Kind: l.Kind, At: time.Unix(ts, 0),
				}, "returned-"+strconv.FormatInt(ts, 10))
			}
		}
		if err != nil {
			return nil, false, err
		}
		if dropped {
			l.State, l.Returns = "expired", returns
			abandoned = append(abandoned, l)
		}
	}
	return abandoned, len(due) > 0, nil
}

// SettleMailbox applies due leases and expiries, and returns the letters that were given up.
func (s *Store) SettleMailbox(ctx context.Context, now time.Time, maxReturns int) ([]MailboxLetter, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	abandoned, changed, err := settleMailboxTx(ctx, tx, now, maxReturns)
	if err != nil || !changed {
		return nil, err
	}
	return abandoned, tx.Commit()
}

// appendMailboxEventTx logs that something is new. It must share the transaction of the change it
// reports, so neither can exist without the other. what tells it from other events
// of the same letter and name; empty for the letter itself and its final reply.
func appendMailboxEventTx(ctx context.Context, tx *sql.Tx, ev MailboxEvent, what string) (MailboxEvent, error) {
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO mbx_positions (recipient, last_cursor) VALUES (?, 1)
		 ON CONFLICT (recipient) DO UPDATE SET last_cursor = last_cursor + 1
		 RETURNING last_cursor`, ev.Recipient).Scan(&ev.Cursor); err != nil {
		return MailboxEvent{}, err
	}
	ev.EventID = ev.LetterID + "/" + ev.Name
	if what != "" {
		ev.EventID += "/" + what
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO mbx_events (recipient, cursor, event_id, name, letter_id, conversation_id, sender, kind, at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.Recipient, ev.Cursor, ev.EventID, ev.Name, ev.LetterID, ev.ConversationID, ev.Sender, ev.Kind, ev.At.Unix())
	return ev, err
}

// checkMailboxRateTx counts what the sender wrote recently, replies included.
func checkMailboxRateTx(ctx context.Context, tx *sql.Tx, sender string, now time.Time, lim MailboxLimits) error {
	// The day comes first: where both are used up, it is the one that lasts.
	for _, w := range []struct {
		window time.Duration
		limit  int
		err    error
	}{{24 * time.Hour, lim.PerDay, ErrMailboxDayLimit}, {time.Hour, lim.PerHour, ErrMailboxRateLimit}} {
		since := now.Add(-w.window).Unix()
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT (SELECT COUNT(*) FROM mbx_letters WHERE sender = ? AND created_at > ?)
			      + (SELECT COUNT(*) FROM mbx_letters WHERE recipient = ? AND replied_at > ?)
			      + (SELECT COUNT(*) FROM mbx_messages WHERE author = ? AND at > ?)`,
			sender, since, sender, since, sender, since).Scan(&n); err != nil {
			return err
		}
		if n >= w.limit {
			return w.err
		}
	}
	return nil
}

// mailboxConversationUseTx counts the letters, replies, questions and answers of a conversation, plus
// what its open requests may still need: a final reply each, and an answer where one is asked for.
// Progress is not counted. It wakes nobody, so it cannot keep two agents talking.
func mailboxConversationUseTx(ctx context.Context, tx *sql.Tx, conversation string, ts int64) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) + COUNT(l.replied_at)
			+ COUNT(*) FILTER (WHERE l.kind = 'request' AND l.state IN ('waiting', 'received') AND l.expires_at > ?2)
			+ COUNT(*) FILTER (WHERE `+asksSQL+` AND l.expires_at > ?2)
			+ (SELECT COUNT(*) FROM mbx_messages WHERE conversation_id = ?1 AND kind <> 'progress')
		 FROM mbx_letters l WHERE l.conversation_id = ?1`, conversation, ts).Scan(&n)
	return n, err
}

// SendMailboxLetter stores a letter and its event. Sending the same letter again returns the
// first one with created = false and writes nothing.
func (s *Store) SendMailboxLetter(ctx context.Context, d MailboxDraft, now time.Time, lim MailboxLimits) (l MailboxLetter, ev MailboxEvent, created bool, err error) {
	fail := func(err error) (MailboxLetter, MailboxEvent, bool, error) {
		return MailboxLetter{}, MailboxEvent{}, false, err
	}
	ts := now.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := requireMailboxRunningTx(ctx, tx); err != nil {
		return fail(err)
	}
	same := func(l MailboxLetter) bool {
		return l.Recipient == d.Recipient && l.Kind == d.Kind && l.Subject == d.Subject && l.Body == d.Body &&
			(d.ConversationID == "" || d.ConversationID == l.ConversationID)
	}
	if d.IdemKey != "" {
		old, err := queryMailboxLetters(ctx, tx, `WHERE l.sender = ? AND l.idem_key = ?`, d.Sender, d.IdemKey)
		if err != nil {
			return fail(err)
		}
		if len(old) > 0 && !same(old[0]) {
			return fail(ErrMailboxKeyReused)
		}
		if len(old) > 0 {
			return old[0], MailboxEvent{}, false, nil
		}
	} else {
		old, err := queryMailboxLetters(ctx, tx, `WHERE l.sender = ? AND l.recipient = ? AND l.expires_at > ? AND
			(l.state = 'waiting' OR (l.state = 'received' AND l.kind = 'request'))`, d.Sender, d.Recipient, ts)
		if err != nil {
			return fail(err)
		}
		for _, l := range old {
			if same(l) {
				return l, MailboxEvent{}, false, nil
			}
		}
	}

	if d.ConversationID == "" {
		if d.ConversationID, err = mailboxID("cnv_"); err != nil {
			return fail(err)
		}
	} else {
		var pair int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM mbx_letters WHERE conversation_id = ?3
			 AND ((sender = ?1 AND recipient = ?2) OR (sender = ?2 AND recipient = ?1))`,
			d.Sender, d.Recipient, d.ConversationID).Scan(&pair); err != nil {
			return fail(err)
		}
		if pair == 0 {
			return fail(ErrMailboxConversation)
		}
		used, err := mailboxConversationUseTx(ctx, tx, d.ConversationID, ts)
		if err != nil {
			return fail(err)
		}
		need := 1
		if d.Kind == "request" {
			need = 2 // its reply must still fit, or the request could never be closed
		}
		if used+need > lim.PerConversation {
			return fail(ErrMailboxHopLimit)
		}
	}
	if err := checkMailboxRateTx(ctx, tx, d.Sender, now, lim); err != nil {
		return fail(err)
	}
	if d.Kind == "request" {
		var open int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM mbx_letters WHERE kind = 'request' AND state IN ('waiting', 'received') AND expires_at > ?3
			 AND ((sender = ?1 AND recipient = ?2) OR (sender = ?2 AND recipient = ?1))`,
			d.Sender, d.Recipient, ts).Scan(&open); err != nil {
			return fail(err)
		}
		if open >= lim.OpenPerPair {
			return fail(ErrMailboxOpenLimit)
		}
	}

	id, err := mailboxID("ltr_")
	if err != nil {
		return fail(err)
	}
	var key any
	if d.IdemKey != "" {
		key = d.IdemKey
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO mbx_letters (letter_id, conversation_id, sender, recipient, kind, subject, body, idem_key, state, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'waiting', ?, ?)`,
		id, d.ConversationID, d.Sender, d.Recipient, d.Kind, d.Subject, d.Body, key, ts, d.ExpiresAt.Unix()); err != nil {
		return fail(err)
	}
	ev, err = appendMailboxEventTx(ctx, tx, MailboxEvent{
		Recipient: d.Recipient, Name: "letter.received", LetterID: id, ConversationID: d.ConversationID,
		Sender: d.Sender, Kind: d.Kind, At: time.Unix(ts, 0),
	}, "")
	if err != nil {
		return fail(err)
	}
	if l, err = getMailboxLetterTx(ctx, tx, id); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return l, ev, true, nil
}

// TakeMailbox hands the agent the oldest thing it has not seen: a letter addressed to it, a reply to
// one of its requests, or a question about one. A request is leased; anything else is simply read.
// found is false, and nothing is written, when the box is empty.
//
// The order is that of the event log, so a request that came back without a reply waits behind what
// arrived before its return. Something whose event was swept is older than anything in the log.
func (s *Store) TakeMailbox(ctx context.Context, agent string, now time.Time, lim MailboxLimits) (l MailboxLetter, found bool, abandoned []MailboxLetter, err error) {
	ts := now.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MailboxLetter{}, false, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := requireMailboxRunningTx(ctx, tx); err != nil {
		return MailboxLetter{}, false, nil, err
	}
	abandoned, changed, err := settleMailboxTx(ctx, tx, now, lim.MaxReturns)
	if err != nil {
		return MailboxLetter{}, false, nil, err
	}
	next, err := queryMailboxLetters(ctx, tx, `WHERE (l.recipient = ?1 AND l.state = 'waiting')
		OR (l.sender = ?1 AND l.state = 'replied' AND l.reply_read_at IS NULL)
		OR (l.sender = ?1 AND `+asksSQL+` AND EXISTS (`+unreadQuestionSQL+`))
		ORDER BY COALESCE((SELECT MAX(e.cursor) FROM mbx_events e
			WHERE e.recipient = ?1 AND e.letter_id = l.letter_id), 0), l.seq LIMIT 1`, agent)
	if err != nil {
		return MailboxLetter{}, false, nil, err
	}
	if len(next) == 0 {
		if changed {
			err = tx.Commit()
		}
		return MailboxLetter{}, false, abandoned, err
	}
	l = next[0]
	switch {
	case l.State == "replied":
		_, err = tx.ExecContext(ctx, `UPDATE mbx_letters SET reply_read_at = ? WHERE letter_id = ?`, ts, l.LetterID)
	case l.State == "received":
		err = readMailboxMessagesTx(ctx, tx, l.LetterID, "question", ts)
	case l.Kind == "request":
		if err = readMailboxMessagesTx(ctx, tx, l.LetterID, "answer", ts); err == nil {
			_, err = tx.ExecContext(ctx,
				`UPDATE mbx_letters SET state = 'received', received_at = COALESCE(received_at, ?), lease_until = ? WHERE letter_id = ?`,
				ts, now.Add(lim.Lease).Unix(), l.LetterID)
		}
	default:
		_, err = tx.ExecContext(ctx,
			`UPDATE mbx_letters SET state = 'received', received_at = ?, closed_at = ? WHERE letter_id = ?`, ts, ts, l.LetterID)
	}
	if err != nil {
		return MailboxLetter{}, false, nil, err
	}
	if l, err = getMailboxLetterTx(ctx, tx, l.LetterID); err != nil {
		return MailboxLetter{}, false, nil, err
	}
	if err := tx.Commit(); err != nil {
		return MailboxLetter{}, false, nil, err
	}
	return l, true, abandoned, nil
}

// openRequestTx reads a request that the agent received and may still write on. A letter that was
// already replied to is returned too, because only the caller knows whether this is a repeat.
func openRequestTx(ctx context.Context, tx *sql.Tx, agent, letterID string, ts int64) (MailboxLetter, error) {
	l, err := getMailboxLetterTx(ctx, tx, letterID)
	switch {
	case err != nil:
		return MailboxLetter{}, err
	case l.Recipient != agent:
		return MailboxLetter{}, ErrNotFound // the letters of others do not exist for this agent
	case l.Kind != "request":
		return MailboxLetter{}, ErrMailboxNotRepliable
	case l.State == "replied":
		return l, nil
	case l.State == "expired" || l.State == "cancelled" || l.ExpiresAt.Unix() <= ts:
		return MailboxLetter{}, ErrMailboxClosed
	case l.ReceivedAt.IsZero() || l.unreadAnswer():
		return MailboxLetter{}, ErrMailboxNotReceived
	}
	return l, nil
}

// lastMessage is the newest message, or an empty one.
func (l MailboxLetter) lastMessage() MailboxMessage {
	if len(l.Messages) == 0 {
		return MailboxMessage{}
	}
	return l.Messages[len(l.Messages)-1]
}

func (l MailboxLetter) unreadAnswer() bool {
	for _, m := range l.Messages {
		if m.Kind == "answer" && m.ReadAt.IsZero() {
			return true
		}
	}
	return false
}

// mailboxWrite runs one step that writes on a letter: the change and its event are stored together,
// or neither is. step returns created = false when it changed nothing.
func (s *Store) mailboxWrite(ctx context.Context, letterID string, step func(tx *sql.Tx) (ev MailboxEvent, created bool, err error)) (l MailboxLetter, ev MailboxEvent, created bool, err error) {
	fail := func(err error) (MailboxLetter, MailboxEvent, bool, error) {
		return MailboxLetter{}, MailboxEvent{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireMailboxRunningTx(ctx, tx); err != nil {
		return fail(err)
	}
	if ev, created, err = step(tx); err != nil {
		return fail(err)
	}
	if l, err = getMailboxLetterTx(ctx, tx, letterID); err != nil {
		return fail(err)
	}
	if !created {
		return l, MailboxEvent{}, false, nil
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return l, ev, true, nil
}

// ReplyMailboxLetter closes a request with its only final reply. Repeating the same reply returns
// the letter with created = false. Work that outlived its lease may still be answered while the
// letter is open, because only one agent can have received it.
func (s *Store) ReplyMailboxLetter(ctx context.Context, agent, letterID, outcome, body string, now time.Time, lim MailboxLimits) (MailboxLetter, MailboxEvent, bool, error) {
	ts := now.Unix()
	return s.mailboxWrite(ctx, letterID, func(tx *sql.Tx) (ev MailboxEvent, created bool, err error) {
		l, err := openRequestTx(ctx, tx, agent, letterID, ts)
		if err != nil {
			return ev, false, err
		}
		if l.State == "replied" {
			if l.ReplyBody != body || l.ReplyOutcome != outcome {
				err = ErrMailboxReplied
			}
			return ev, false, err
		}
		if err := checkMailboxRateTx(ctx, tx, agent, now, lim); err != nil {
			return ev, false, err
		}
		if err := readMailboxMessagesTx(ctx, tx, letterID, "question", ts); err != nil {
			return ev, false, err // it needs no answer any more
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE mbx_letters SET state = 'replied', reply_outcome = ?, reply_body = ?, replied_at = ?, closed_at = ?, lease_until = NULL
			 WHERE letter_id = ?`, outcome, body, ts, ts, letterID); err != nil {
			return ev, false, err
		}
		ev, err = appendMailboxEventTx(ctx, tx, MailboxEvent{
			Recipient: l.Sender, Name: "letter.replied", LetterID: letterID, ConversationID: l.ConversationID,
			Sender: agent, Kind: "reply", At: time.Unix(ts, 0),
		}, "")
		return ev, true, err
	})
}

// NoteMailboxProgress adds a progress note to a request and leases it anew. It makes no event: the
// sender sees the note when it looks, and nobody is woken for it.
func (s *Store) NoteMailboxProgress(ctx context.Context, agent, letterID, body string, now time.Time, lim MailboxLimits) (MailboxLetter, bool, error) {
	ts := now.Unix()
	l, _, created, err := s.mailboxWrite(ctx, letterID, func(tx *sql.Tx) (ev MailboxEvent, created bool, err error) {
		l, err := openRequestTx(ctx, tx, agent, letterID, ts)
		if err != nil {
			return ev, false, err
		}
		if l.State == "replied" {
			return ev, false, ErrMailboxReplied
		}
		if err := checkMailboxRateTx(ctx, tx, agent, now, lim); err != nil {
			return ev, false, err
		}
		// The recipient went on without the answer, so nothing is asked any more.
		if err := readMailboxMessagesTx(ctx, tx, letterID, "question", ts); err != nil {
			return ev, false, err
		}
		if _, err := addMailboxMessageTx(ctx, tx, l, agent, "progress", body, ts); err != nil {
			return ev, false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE mbx_letters SET state = 'received', lease_until = ? WHERE letter_id = ?`,
			now.Add(lim.Lease).Unix(), letterID)
		return ev, true, err
	})
	return l, created, err
}

// AskMailboxSender keeps a request open and waits, without a lease, for its sender to answer. The
// letter lives on until expiresAt, because a human may have to be found first.
func (s *Store) AskMailboxSender(ctx context.Context, agent, letterID, body string, expiresAt, now time.Time, lim MailboxLimits) (MailboxLetter, MailboxEvent, bool, error) {
	ts := now.Unix()
	return s.mailboxWrite(ctx, letterID, func(tx *sql.Tx) (ev MailboxEvent, created bool, err error) {
		l, err := openRequestTx(ctx, tx, agent, letterID, ts)
		if err != nil {
			return ev, false, err
		}
		if l.State == "replied" {
			return ev, false, ErrMailboxReplied
		}
		if last := l.lastMessage(); l.Asks() && last.Kind == "question" && last.Body == body {
			return ev, false, nil
		}
		used, err := mailboxConversationUseTx(ctx, tx, l.ConversationID, ts)
		if err != nil {
			return ev, false, err
		}
		need := 2 // the question and its answer
		if l.Asks() {
			need = 1 // the place of the answer is kept already
		}
		if used+need > lim.PerConversation {
			return ev, false, ErrMailboxHopLimit
		}
		if err := checkMailboxRateTx(ctx, tx, agent, now, lim); err != nil {
			return ev, false, err
		}
		if err := readMailboxMessagesTx(ctx, tx, letterID, "question", ts); err != nil {
			return ev, false, err // the new question takes the place of an unread one
		}
		n, err := addMailboxMessageTx(ctx, tx, l, agent, "question", body, ts)
		if err != nil {
			return ev, false, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE mbx_letters SET state = 'received', lease_until = NULL, expires_at = MAX(expires_at, ?) WHERE letter_id = ?`,
			expiresAt.Unix(), letterID); err != nil {
			return ev, false, err
		}
		ev, err = appendMailboxEventTx(ctx, tx, MailboxEvent{
			Recipient: l.Sender, Name: "letter.replied", LetterID: letterID, ConversationID: l.ConversationID,
			Sender: agent, Kind: "question", At: time.Unix(ts, 0),
		}, strconv.FormatInt(n, 10))
		return ev, true, err
	})
}

// AnswerMailboxQuestion puts a request back into the recipient's box, with the answer it asked for.
func (s *Store) AnswerMailboxQuestion(ctx context.Context, agent, letterID, body string, expiresAt, now time.Time, lim MailboxLimits) (MailboxLetter, MailboxEvent, bool, error) {
	ts := now.Unix()
	return s.mailboxWrite(ctx, letterID, func(tx *sql.Tx) (ev MailboxEvent, created bool, err error) {
		l, err := getMailboxLetterTx(ctx, tx, letterID)
		switch last := l.lastMessage(); {
		case err != nil:
			return ev, false, err
		case l.Sender != agent:
			return ev, false, ErrNotFound
		case last.Kind == "answer" && last.Body == body:
			return ev, false, nil
		case l.State == "expired" || l.State == "cancelled" || l.ExpiresAt.Unix() <= ts:
			return ev, false, ErrMailboxClosed
		case !l.Asks():
			return ev, false, ErrMailboxNotAsking
		}
		if err := checkMailboxRateTx(ctx, tx, agent, now, lim); err != nil {
			return ev, false, err
		}
		if err := readMailboxMessagesTx(ctx, tx, letterID, "question", ts); err != nil {
			return ev, false, err
		}
		n, err := addMailboxMessageTx(ctx, tx, l, agent, "answer", body, ts)
		if err != nil {
			return ev, false, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE mbx_letters SET state = 'waiting', returns = 0, expires_at = MAX(expires_at, ?) WHERE letter_id = ?`,
			expiresAt.Unix(), letterID); err != nil {
			return ev, false, err
		}
		ev, err = appendMailboxEventTx(ctx, tx, MailboxEvent{
			Recipient: l.Recipient, Name: "letter.received", LetterID: letterID, ConversationID: l.ConversationID,
			Sender: agent, Kind: "answer", At: time.Unix(ts, 0),
		}, strconv.FormatInt(n, 10))
		return ev, true, err
	})
}

// GetMailboxLetter returns a letter the agent wrote or received. An empty agent is the human, who
// sees every letter. Anything else is ErrNotFound.
func (s *Store) GetMailboxLetter(ctx context.Context, agent, letterID string) (MailboxLetter, error) {
	out, err := queryMailboxLetters(ctx, s.db,
		`WHERE l.letter_id = ?1 AND (?2 = '' OR l.sender = ?2 OR l.recipient = ?2)`, letterID, agent)
	if err != nil {
		return MailboxLetter{}, err
	}
	if len(out) == 0 {
		return MailboxLetter{}, ErrNotFound
	}
	out[0].Messages, err = queryMailboxMessages(ctx, s.db, letterID)
	return out[0], err
}

// MarkMailboxReplyRead records that the sender of the request has seen its reply, or its question.
func (s *Store) MarkMailboxReplyRead(ctx context.Context, agent, letterID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE mbx_letters SET reply_read_at = ? WHERE letter_id = ? AND sender = ? AND state = 'replied' AND reply_read_at IS NULL`,
		now.Unix(), letterID, agent)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE mbx_messages SET read_at = ? WHERE letter_id = ? AND kind = 'question' AND read_at IS NULL
		 AND EXISTS (SELECT 1 FROM mbx_letters WHERE letter_id = mbx_messages.letter_id AND sender = ?)`,
		now.Unix(), letterID, agent)
	return err
}

// ListMailboxLetters returns the newest letters of an agent, or everyone's for the human ("").
func (s *Store) ListMailboxLetters(ctx context.Context, agent string, limit int) ([]MailboxLetter, error) {
	return queryMailboxLetters(ctx, s.db,
		`WHERE ?1 = '' OR l.sender = ?1 OR l.recipient = ?1 ORDER BY l.seq DESC LIMIT ?2`, agent, limit)
}

// ListMailboxConversation returns the letters of a conversation, oldest first, with what was written
// on them in between.
func (s *Store) ListMailboxConversation(ctx context.Context, conversation string) ([]MailboxLetter, error) {
	out, err := queryMailboxLetters(ctx, s.db, `WHERE l.conversation_id = ? ORDER BY l.seq`, conversation)
	for i := range out {
		if err == nil {
			out[i].Messages, err = queryMailboxMessages(ctx, s.db, out[i].LetterID)
		}
	}
	return out, err
}

// requireRow turns "nothing matched" into missing.
func requireRow(res sql.Result, missing error) error {
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		err = missing
	}
	return err
}

// Open reports whether the letter can still be received or answered.
func (l MailboxLetter) Open() bool {
	return l.State == "waiting" || l.State == "received" && l.Kind == "request"
}

// Asks reports whether the recipient waits for the sender's answer.
func (l MailboxLetter) Asks() bool {
	return l.State == "received" && l.Kind == "request" && l.LeaseUntil.IsZero()
}

// UnreadNews reports whether the sender has something on this letter that it has not read.
func (l MailboxLetter) UnreadNews() bool {
	if l.State == "replied" {
		return l.ReplyReadAt.IsZero()
	}
	last := MailboxMessage{}
	for _, m := range l.Messages {
		if m.Kind == "question" {
			last = m
		}
	}
	return l.Asks() && last.Seq != 0 && last.ReadAt.IsZero()
}

// TaskState is the state of the A2A task that this request corresponds to. A notice is not a task
// and has none. A lease that ran out does not show: for the sender the work is still going on.
func (l MailboxLetter) TaskState() string {
	switch {
	case l.Kind != "request":
		return ""
	case l.Asks():
		return "INPUT_REQUIRED"
	case l.State == "waiting" && l.ReceivedAt.IsZero():
		return "SUBMITTED"
	case l.State == "waiting" || l.State == "received":
		return "WORKING"
	case l.State == "cancelled":
		return "CANCELED"
	case l.State == "replied" && l.ReplyOutcome == "done":
		return "COMPLETED"
	case l.State == "replied" && l.ReplyOutcome != "failed":
		return "REJECTED" // cannot, and needs_human from the time when it closed the letter
	}
	return "FAILED" // failed or expired
}

// CancelMailboxLetter withdraws an open letter on behalf of the human.
func (s *Store) CancelMailboxLetter(ctx context.Context, letterID string, now time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE mbx_letters SET state = 'cancelled', lease_until = NULL, closed_at = ?
		 WHERE letter_id = ? AND (state = 'waiting' OR (state = 'received' AND kind = 'request'))`, now.Unix(), letterID)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

// CheckMailbox counts what is new for an agent without taking, or revealing, any of it. after < 0
// means the caller has no position yet.
func (s *Store) CheckMailbox(ctx context.Context, agent string, after int64, now time.Time) (MailboxCheck, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MailboxCheck{}, err
	}
	defer func() { _ = tx.Rollback() }()

	c := MailboxCheck{BySender: map[string]int{}}
	if c.Stopped, err = mailboxStoppedTx(ctx, tx); err != nil {
		return MailboxCheck{}, err
	}
	// A lease that ran out counts as waiting, although nothing has moved the letter yet.
	rows, err := tx.QueryContext(ctx,
		`SELECT sender, 0, COUNT(*) FROM mbx_letters
		 WHERE recipient = ?1 AND expires_at > ?2 AND (state = 'waiting' OR (state = 'received' AND lease_until <= ?2))
		 GROUP BY sender
		 UNION ALL
		 SELECT recipient, 1, COUNT(*) FROM mbx_letters l
		 WHERE sender = ?1 AND ((state = 'replied' AND reply_read_at IS NULL)
			OR (`+asksSQL+` AND expires_at > ?2 AND EXISTS (`+unreadQuestionSQL+`)))
		 GROUP BY recipient`, agent, now.Unix())
	if err != nil {
		return MailboxCheck{}, err
	}
	for rows.Next() {
		var from string
		var reply bool
		var n int
		if err := rows.Scan(&from, &reply, &n); err != nil {
			_ = rows.Close()
			return MailboxCheck{}, err
		}
		c.BySender[from] += n
		if reply {
			c.Replies += n
		} else {
			c.Letters += n
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return MailboxCheck{}, err
	}
	var trimmed int64
	err = tx.QueryRowContext(ctx,
		`SELECT last_cursor, trimmed_cursor FROM mbx_positions WHERE recipient = ?`, agent).Scan(&c.Cursor, &trimmed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return MailboxCheck{}, err
	}
	if after >= 0 {
		c.Truncated = after < trimmed
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM mbx_events WHERE recipient = ? AND cursor > ?`, agent, after).Scan(&c.NewEvents); err != nil {
			return MailboxCheck{}, err
		}
	}
	return c, nil
}

// Unread is everything the agent has not seen.
func (c MailboxCheck) Unread() int { return c.Letters + c.Replies }

// MailboxStoppedAt returns when the human stopped the mailbox, or zero.
func (s *Store) MailboxStoppedAt(ctx context.Context) (time.Time, error) {
	var ts int64
	err := s.db.QueryRowContext(ctx, `SELECT stopped_at FROM mbx_stop WHERE id = 1`).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(ts, 0), nil
}

// SetMailboxStopped stops or resumes every exchange. It survives a restart.
func (s *Store) SetMailboxStopped(ctx context.Context, stopped bool, now time.Time) error {
	var err error
	if stopped {
		_, err = s.db.ExecContext(ctx, `INSERT INTO mbx_stop (id, stopped_at) VALUES (1, ?) ON CONFLICT (id) DO NOTHING`, now.Unix())
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM mbx_stop`)
	}
	return err
}

// CreateMailboxAgentKey stores a new key. An agent has at most one active key.
func (s *Store) CreateMailboxAgentKey(ctx context.Context, k MailboxAgentKey) error {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO mbx_agent_keys (key_hash, key_id, agent, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (agent) WHERE revoked = 0 DO NOTHING`, k.KeyHash, k.KeyID, k.Agent, k.CreatedAt.Unix())
	if err != nil {
		return err
	}
	return requireRow(res, ErrMailboxAgentKeyTaken)
}

// FindMailboxAgent returns an active key by its hash, and with it the agent it belongs to.
func (s *Store) FindMailboxAgent(ctx context.Context, keyHash string) (MailboxAgentKey, error) {
	k := MailboxAgentKey{KeyHash: keyHash}
	var created int64
	err := s.db.QueryRowContext(ctx,
		`SELECT key_id, agent, created_at FROM mbx_agent_keys WHERE key_hash = ? AND revoked = 0`, keyHash).Scan(&k.KeyID, &k.Agent, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxAgentKey{}, ErrNotFound
	}
	k.CreatedAt = time.Unix(created, 0)
	return k, err
}

// ListMailboxAgentKeys returns the active keys.
func (s *Store) ListMailboxAgentKeys(ctx context.Context) ([]MailboxAgentKey, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT key_hash, key_id, agent, created_at FROM mbx_agent_keys WHERE revoked = 0 ORDER BY agent`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxAgentKey
	for rows.Next() {
		var k MailboxAgentKey
		var created int64
		if err := rows.Scan(&k.KeyHash, &k.KeyID, &k.Agent, &created); err != nil {
			return nil, err
		}
		k.CreatedAt = time.Unix(created, 0)
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeMailboxAgentKey stops one agent.
func (s *Store) RevokeMailboxAgentKey(ctx context.Context, keyID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE mbx_agent_keys SET revoked = 1 WHERE key_id = ? AND revoked = 0`, keyID)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

// SweepMailbox deletes letters and events older than keep. Open letters expire long before that.
func (s *Store) SweepMailbox(ctx context.Context, now time.Time, keep time.Duration) (int64, error) {
	total, err := s.sweepMailboxAccess(ctx, now, keep)
	if err != nil {
		return total, err
	}
	n, err := s.sweepMailboxLetters(ctx, now, keep)
	return total + n, err
}

func (s *Store) sweepMailboxLetters(ctx context.Context, now time.Time, keep time.Duration) (int64, error) {
	before := now.Add(-keep).Unix()
	var old int
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM mbx_events WHERE at < ?1)
		     OR EXISTS (SELECT 1 FROM mbx_letters WHERE closed_at < ?1)`, before).Scan(&old); err != nil || old == 0 {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var total int64
	for _, q := range []string{
		// Remember what is gone, so that a reader who was away learns that it missed something.
		`UPDATE mbx_positions SET trimmed_cursor = MAX(trimmed_cursor,
			COALESCE((SELECT MAX(cursor) FROM mbx_events e WHERE e.recipient = mbx_positions.recipient AND e.at < ?1), 0))
		 WHERE EXISTS (SELECT 1 FROM mbx_events e WHERE e.recipient = mbx_positions.recipient AND e.at < ?1)`,
		`DELETE FROM mbx_events WHERE at < ?1`,
		`DELETE FROM mbx_messages WHERE letter_id IN (SELECT letter_id FROM mbx_letters WHERE closed_at < ?1)`,
		`DELETE FROM mbx_letters WHERE closed_at < ?1`,
	} {
		res, err := tx.ExecContext(ctx, q, before)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, tx.Commit()
}
