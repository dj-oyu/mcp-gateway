package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// mailboxAccessSchemaSQL implements docs/spec/08-agent-mailbox.md §3.3 and §5.
//
// The tokens of a mailbox connection are not in the oauth_* tables on purpose. /mcp looks only
// there, so no version of the gateway can take a mailbox token for a key to everything.
const mailboxAccessSchemaSQL = `
CREATE TABLE IF NOT EXISTS mbx_connections (
    conn_id TEXT PRIMARY KEY,
    agent TEXT NOT NULL,
    client_id TEXT NOT NULL,
    client_name TEXT NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS mbx_connections_by_client ON mbx_connections(client_id, agent);

CREATE TABLE IF NOT EXISTS mbx_connection_tokens (
    token_hash TEXT PRIMARY KEY,
    conn_id TEXT NOT NULL REFERENCES mbx_connections(conn_id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    expires_at INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS mbx_connection_tokens_by_connection ON mbx_connection_tokens(conn_id);

CREATE TABLE IF NOT EXISTS mbx_callback_hosts (
    agent TEXT NOT NULL,
    host TEXT NOT NULL,
    allowed INTEGER NOT NULL DEFAULT 0,
    at INTEGER NOT NULL,
    PRIMARY KEY (agent, host)
);

CREATE TABLE IF NOT EXISTS mbx_subscriptions (
    sub_id TEXT PRIMARY KEY,
    principal TEXT NOT NULL,
    agent TEXT NOT NULL,
    name TEXT NOT NULL,
    url TEXT NOT NULL,
    secret TEXT NOT NULL,
    old_secret TEXT NOT NULL DEFAULT '',
    old_secret_until INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    expires_at INTEGER,
    acked_cursor INTEGER NOT NULL,
    pending_cursor INTEGER NOT NULL DEFAULT 0,
    message_id TEXT NOT NULL DEFAULT '',
    wake_seq INTEGER NOT NULL DEFAULT 0,
    tries INTEGER NOT NULL DEFAULT 0,
    next_try_at INTEGER NOT NULL DEFAULT 0,
    delivered_at INTEGER,
    failed_at INTEGER,
    last_error TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS mbx_wakes (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    agent TEXT NOT NULL,
    via TEXT NOT NULL,
    cursor INTEGER NOT NULL,
    letter_id TEXT NOT NULL,
    at INTEGER NOT NULL,
    outcome TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS mbx_wakes_by_agent ON mbx_wakes(agent, at);

CREATE TABLE IF NOT EXISTS mbx_starts (
    agent TEXT PRIMARY KEY,
    url TEXT NOT NULL,
    token TEXT NOT NULL,
    set_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS mbx_peers (
    agent TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    added_at INTEGER NOT NULL
);
`

// MailboxConnection is the permission of one OAuth client to act as one agent at the mailbox.
type MailboxConnection struct {
	ID         string
	Agent      string
	ClientID   string
	ClientName string // self-declared by the client
	CreatedAt  time.Time
}

// MailboxTokens are the hashes of a new pair of tokens.
type MailboxTokens struct {
	Access, Refresh               string
	AccessExpires, RefreshExpires time.Time
}

func addMailboxTokensTx(ctx context.Context, tx *sql.Tx, connID string, t MailboxTokens) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO mbx_connection_tokens (token_hash, conn_id, kind, expires_at) VALUES (?2, ?1, 'access', ?3), (?4, ?1, 'refresh', ?5)`,
		connID, t.Access, t.AccessExpires.Unix(), t.Refresh, t.RefreshExpires.Unix())
	return err
}

// CreateMailboxConnection stores a permission that the human gave. The same client asking again for
// the same agent replaces its earlier connection.
func (s *Store) CreateMailboxConnection(ctx context.Context, c MailboxConnection, t MailboxTokens) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM mbx_connection_tokens WHERE conn_id IN (SELECT conn_id FROM mbx_connections WHERE client_id = ? AND agent = ?)`,
		`DELETE FROM mbx_connections WHERE client_id = ? AND agent = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, c.ClientID, c.Agent); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO mbx_connections (conn_id, agent, client_id, client_name, created_at) VALUES (?, ?, ?, ?, ?)`,
		c.ID, c.Agent, c.ClientID, c.ClientName, c.CreatedAt.Unix()); err != nil {
		return err
	}
	if err := addMailboxTokensTx(ctx, tx, c.ID, t); err != nil {
		return err
	}
	return tx.Commit()
}

// RotateMailboxConnection exchanges a refresh token for a new pair. A refresh token that comes a
// second time was copied by somebody, so it ends the connection. When t names the same refresh token
// again, that one stays valid instead, until t.RefreshExpires.
func (s *Store) RotateMailboxConnection(ctx context.Context, refreshHash, clientID string, now time.Time, t MailboxTokens) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var connID, owner string
	var expires int64
	var used bool
	err = tx.QueryRowContext(ctx,
		`SELECT c.conn_id, c.client_id, t.expires_at, t.used FROM mbx_connection_tokens t
		 JOIN mbx_connections c ON c.conn_id = t.conn_id WHERE t.token_hash = ? AND t.kind = 'refresh'`, refreshHash).
		Scan(&connID, &owner, &expires, &used)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case owner != clientID:
		return ErrClientMatch
	case expires <= now.Unix():
		return ErrExpired
	case used:
		if err := deleteMailboxConnectionTx(ctx, tx, connID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return ErrTokenReuse
	}
	retire := `UPDATE mbx_connection_tokens SET used = 1 WHERE token_hash = ?`
	if t.Refresh == refreshHash {
		retire = `DELETE FROM mbx_connection_tokens WHERE token_hash = ?` // it is added again below
	}
	if _, err := tx.ExecContext(ctx, retire, refreshHash); err != nil {
		return err
	}
	if err := addMailboxTokensTx(ctx, tx, connID, t); err != nil {
		return err
	}
	return tx.Commit()
}

// FindMailboxConnection returns the connection that an access token belongs to.
func (s *Store) FindMailboxConnection(ctx context.Context, accessHash string, now time.Time) (MailboxConnection, error) {
	var c MailboxConnection
	var created int64
	err := s.db.QueryRowContext(ctx,
		`SELECT c.conn_id, c.agent, c.client_id, c.client_name, c.created_at FROM mbx_connection_tokens t
		 JOIN mbx_connections c ON c.conn_id = t.conn_id
		 WHERE t.token_hash = ? AND t.kind = 'access' AND t.expires_at > ?`, accessHash, now.Unix()).
		Scan(&c.ID, &c.Agent, &c.ClientID, &c.ClientName, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxConnection{}, ErrNotFound
	}
	c.CreatedAt = time.Unix(created, 0)
	return c, err
}

// ListMailboxConnections returns the connections that can still be used at now.
func (s *Store) ListMailboxConnections(ctx context.Context, now time.Time) ([]MailboxConnection, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT conn_id, agent, client_id, client_name, created_at FROM mbx_connections c
		 WHERE EXISTS (SELECT 1 FROM mbx_connection_tokens t WHERE t.conn_id = c.conn_id AND t.used = 0 AND t.expires_at > ?)
		 ORDER BY agent, created_at`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxConnection
	for rows.Next() {
		var c MailboxConnection
		var created int64
		if err := rows.Scan(&c.ID, &c.Agent, &c.ClientID, &c.ClientName, &created); err != nil {
			return nil, err
		}
		c.CreatedAt = time.Unix(created, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

func deleteMailboxConnectionTx(ctx context.Context, tx *sql.Tx, connID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM mbx_connection_tokens WHERE conn_id = ?`, connID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM mbx_connections WHERE conn_id = ?`, connID)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

// DeleteMailboxConnection ends a connection and all its tokens at once.
func (s *Store) DeleteMailboxConnection(ctx context.Context, connID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteMailboxConnectionTx(ctx, tx, connID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteMailboxConnectionByToken ends the connection that a token of either kind belongs to.
func (s *Store) DeleteMailboxConnectionByToken(ctx context.Context, tokenHash string) error {
	var connID string
	err := s.db.QueryRowContext(ctx, `SELECT conn_id FROM mbx_connection_tokens WHERE token_hash = ?`, tokenHash).Scan(&connID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return s.DeleteMailboxConnection(ctx, connID)
}

// sweepMailboxAccess deletes what has run out. It writes nothing when there is nothing to delete.
func (s *Store) sweepMailboxAccess(ctx context.Context, now time.Time, keep time.Duration) (int64, error) {
	ts, old := now.Unix(), now.Add(-keep).Unix()
	var total int64
	for _, d := range []struct {
		from, where string
		arg         int64
	}{
		{"mbx_connection_tokens", "expires_at <= ?", ts},
		{"mbx_connections", "created_at <= ? AND NOT EXISTS (SELECT 1 FROM mbx_connection_tokens t WHERE t.conn_id = mbx_connections.conn_id)", ts},
		{"mbx_subscriptions", "expires_at <= ?", ts},
		{"mbx_callback_hosts", "allowed = 0 AND at <= ?", old},
		{"mbx_wakes", "at <= ?", old},
	} {
		var found bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+d.from+` WHERE `+d.where+`)`, d.arg).Scan(&found); err != nil {
			return total, err
		}
		if !found {
			continue
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM `+d.from+` WHERE `+d.where, d.arg)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// ---- Where a webhook may go ----

// MailboxCallbackHost is a host that an agent asked to be told at.
type MailboxCallbackHost struct {
	Agent, Host string
	Allowed     bool // by the human
	At          time.Time
}

// maxAskedHosts bounds what one agent can put on the human's screen.
const maxAskedHosts = 5

// AskMailboxCallbackHost reports whether the human allowed the host, and remembers the question if
// they did not. asked is true when the question is new.
func (s *Store) AskMailboxCallbackHost(ctx context.Context, agent, host string, now time.Time) (allowed, asked bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT allowed FROM mbx_callback_hosts WHERE agent = ? AND host = ?`, agent, host).Scan(&allowed)
	if !errors.Is(err, sql.ErrNoRows) {
		return allowed, false, err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO mbx_callback_hosts (agent, host, at) SELECT ?1, ?2, ?3
		 WHERE (SELECT COUNT(*) FROM mbx_callback_hosts WHERE agent = ?1 AND allowed = 0) < ?4`, agent, host, now.Unix(), maxAskedHosts)
	if err != nil {
		return false, false, err
	}
	n, err := res.RowsAffected()
	return false, n > 0, err
}

func (s *Store) MailboxCallbackAllowed(ctx context.Context, agent, host string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM mbx_callback_hosts WHERE agent = ? AND host = ? AND allowed = 1)`, agent, host).Scan(&ok)
	return ok, err
}

// SetMailboxCallbackHost records the human's answer. No removes the host.
func (s *Store) SetMailboxCallbackHost(ctx context.Context, agent, host string, allowed bool) error {
	q := `DELETE FROM mbx_callback_hosts WHERE agent = ? AND host = ?`
	if allowed {
		q = `UPDATE mbx_callback_hosts SET allowed = 1 WHERE agent = ? AND host = ?`
	}
	res, err := s.db.ExecContext(ctx, q, agent, host)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

func (s *Store) ListMailboxCallbackHosts(ctx context.Context) ([]MailboxCallbackHost, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, host, allowed, at FROM mbx_callback_hosts ORDER BY allowed, agent, host`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxCallbackHost
	for rows.Next() {
		var h MailboxCallbackHost
		var at int64
		if err := rows.Scan(&h.Agent, &h.Host, &h.Allowed, &at); err != nil {
			return nil, err
		}
		h.At = time.Unix(at, 0)
		out = append(out, h)
	}
	return out, rows.Err()
}

// ---- Events and subscriptions ----

// MailboxPosition is where the events of an agent end, and up to where they have been deleted.
func (s *Store) MailboxPosition(ctx context.Context, agent string) (last, trimmed int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT last_cursor, trimmed_cursor FROM mbx_positions WHERE recipient = ?`, agent).Scan(&last, &trimmed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return last, trimmed, err
}

// LastMailboxEventBefore returns the position of the last event older than t, or 0.
func (s *Store) LastMailboxEventBefore(ctx context.Context, agent string, t time.Time) (cursor int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(cursor), 0) FROM mbx_events WHERE recipient = ? AND at < ?`, agent, t.Unix()).Scan(&cursor)
	return cursor, err
}

// ListMailboxEvents returns the events for an agent with one of the names after a position, oldest
// first, and the position up to which there are no others. more means that the limit cut them off.
func (s *Store) ListMailboxEvents(ctx context.Context, agent, name string, after int64, limit int) (evs []MailboxEvent, upTo int64, more bool, err error) {
	if upTo, _, err = s.MailboxPosition(ctx, agent); err != nil {
		return nil, 0, false, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT cursor, event_id, letter_id, conversation_id, sender, kind, at FROM mbx_events
		 WHERE recipient = ? AND name = ? AND cursor > ? AND cursor <= ? ORDER BY cursor LIMIT ?`, agent, name, after, upTo, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		ev := MailboxEvent{Recipient: agent, Name: name}
		var at int64
		if err := rows.Scan(&ev.Cursor, &ev.EventID, &ev.LetterID, &ev.ConversationID, &ev.Sender, &ev.Kind, &at); err != nil {
			return nil, 0, false, err
		}
		ev.At = time.Unix(at, 0)
		evs = append(evs, ev)
	}
	if len(evs) > limit {
		evs, more = evs[:limit], true
		upTo = evs[limit-1].Cursor
	}
	return evs, upTo, more, rows.Err()
}

// NextUnreadMailboxEvent returns the first event after a position whose letter, reply or question
// still waits to be read. Nobody needs to be woken for the others.
func (s *Store) NextUnreadMailboxEvent(ctx context.Context, agent, name string, after int64, now time.Time) (MailboxEvent, error) {
	return s.unreadMailboxEvent(ctx, agent, name, after, now, "ASC")
}

// LastUnreadMailboxEvent is the same for the last one, of any name.
func (s *Store) LastUnreadMailboxEvent(ctx context.Context, agent string, after int64, now time.Time) (MailboxEvent, error) {
	return s.unreadMailboxEvent(ctx, agent, "", after, now, "DESC")
}

func (s *Store) unreadMailboxEvent(ctx context.Context, agent, name string, after int64, now time.Time, order string) (MailboxEvent, error) {
	ev := MailboxEvent{Recipient: agent}
	var at int64
	err := s.db.QueryRowContext(ctx,
		`SELECT e.cursor, e.event_id, e.name, e.letter_id, e.conversation_id, e.sender, e.kind, e.at
		 FROM mbx_events e JOIN mbx_letters l ON l.letter_id = e.letter_id
		 WHERE e.recipient = ?1 AND (?2 = '' OR e.name = ?2) AND e.cursor > ?3 AND CASE
			WHEN e.name = 'letter.received' THEN l.state = 'waiting' AND l.expires_at > ?4
			WHEN e.kind = 'question' THEN `+asksSQL+` AND l.expires_at > ?4 AND EXISTS (`+unreadQuestionSQL+`)
			ELSE l.state = 'replied' AND l.reply_read_at IS NULL END
		 ORDER BY e.cursor `+order+` LIMIT 1`, agent, name, after, now.Unix()).
		Scan(&ev.Cursor, &ev.EventID, &ev.Name, &ev.LetterID, &ev.ConversationID, &ev.Sender, &ev.Kind, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxEvent{}, ErrNotFound
	}
	ev.At = time.Unix(at, 0)
	return ev, err
}

// MailboxSubscription is a webhook subscription to one kind of event.
type MailboxSubscription struct {
	ID        string
	Principal string // the key or the connection that made it; it ends with that
	Agent     string
	Name      string
	URL       string
	Secret    string // signing secret as the client gave it; never shown or logged
	OldSecret string // still used for signing until OldUntil
	OldUntil  time.Time
	CreatedAt time.Time
	ExpiresAt time.Time // zero: none

	Acked       int64  // every unread event up to here was delivered
	Pending     int64  // the event that is being delivered, or 0
	MessageID   string // of Pending; the same on every try
	WakeSeq     int64  // the MailboxWake of Pending
	Tries       int
	NextTry     time.Time
	DeliveredAt time.Time
	FailedAt    time.Time // zero while the last try went well
	LastError   string
}

const subscriptionColumns = `sub_id, principal, agent, name, url, secret, old_secret, old_secret_until, created_at,
	COALESCE(expires_at, 0), acked_cursor, pending_cursor, message_id, wake_seq, tries, next_try_at, COALESCE(delivered_at, 0), COALESCE(failed_at, 0), last_error`

func unixOrZero(ts int64) time.Time {
	if ts == 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

func nullUnix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

func scanSubscription(scan func(...any) error) (MailboxSubscription, error) {
	var b MailboxSubscription
	var oldUntil, created, expires, next, delivered, failed int64
	err := scan(&b.ID, &b.Principal, &b.Agent, &b.Name, &b.URL, &b.Secret, &b.OldSecret, &oldUntil, &created,
		&expires, &b.Acked, &b.Pending, &b.MessageID, &b.WakeSeq, &b.Tries, &next, &delivered, &failed, &b.LastError)
	b.OldUntil, b.CreatedAt, b.ExpiresAt = unixOrZero(oldUntil), unixOrZero(created), unixOrZero(expires)
	b.NextTry, b.DeliveredAt, b.FailedAt = unixOrZero(next), unixOrZero(delivered), unixOrZero(failed)
	return b, err
}

// PutMailboxSubscription creates or replaces a subscription as a whole.
func (s *Store) PutMailboxSubscription(ctx context.Context, b MailboxSubscription) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO mbx_subscriptions (sub_id, principal, agent, name, url, secret, old_secret, old_secret_until, created_at,
			expires_at, acked_cursor, pending_cursor, message_id, wake_seq, tries, next_try_at, delivered_at, failed_at, last_error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.Principal, b.Agent, b.Name, b.URL, b.Secret, b.OldSecret, zeroUnix(b.OldUntil), b.CreatedAt.Unix(),
		nullUnix(b.ExpiresAt), b.Acked, b.Pending, b.MessageID, b.WakeSeq, b.Tries, zeroUnix(b.NextTry), nullUnix(b.DeliveredAt), nullUnix(b.FailedAt), b.LastError)
	return err
}

func zeroUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// RefreshMailboxSubscription saves what a client may change on a living subscription. The delivery
// goes on beside it.
func (s *Store) RefreshMailboxSubscription(ctx context.Context, b MailboxSubscription) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE mbx_subscriptions SET secret = ?, old_secret = ?, old_secret_until = ?, expires_at = ? WHERE sub_id = ?`,
		b.Secret, b.OldSecret, zeroUnix(b.OldUntil), nullUnix(b.ExpiresAt), b.ID)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

// UpdateMailboxDelivery saves how the delivery of a subscription goes, and nothing else, because the
// client may have changed the rest in the meantime.
func (s *Store) UpdateMailboxDelivery(ctx context.Context, b MailboxSubscription) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE mbx_subscriptions SET acked_cursor = MAX(acked_cursor, ?), pending_cursor = ?, message_id = ?, wake_seq = ?, tries = ?, next_try_at = ?,
			delivered_at = ?, failed_at = ?, last_error = ? WHERE sub_id = ?`,
		b.Acked, b.Pending, b.MessageID, b.WakeSeq, b.Tries, zeroUnix(b.NextTry), nullUnix(b.DeliveredAt), nullUnix(b.FailedAt), b.LastError, b.ID)
	return err
}

func (s *Store) GetMailboxSubscription(ctx context.Context, id string) (MailboxSubscription, error) {
	b, err := scanSubscription(s.db.QueryRowContext(ctx, `SELECT `+subscriptionColumns+` FROM mbx_subscriptions WHERE sub_id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return MailboxSubscription{}, ErrNotFound
	}
	return b, err
}

// ListMailboxSubscriptions returns the subscriptions that have not run out at now.
func (s *Store) ListMailboxSubscriptions(ctx context.Context, now time.Time) ([]MailboxSubscription, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+subscriptionColumns+` FROM mbx_subscriptions WHERE expires_at IS NULL OR expires_at > ? ORDER BY agent, created_at, sub_id`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxSubscription
	for rows.Next() {
		b, err := scanSubscription(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) DeleteMailboxSubscription(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mbx_subscriptions WHERE sub_id = ?`, id)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

// ---- Start URLs ----

// MailboxStart is how to start an agent, as the human entered it in the Web UI.
type MailboxStart struct {
	Agent string
	URL   string // secret, never shown or logged
	Token string // secret, never shown or logged. Kept as it is, because every call sends it.
	SetAt time.Time
}

// PutMailboxStart creates or replaces the start URL of an agent.
func (s *Store) PutMailboxStart(ctx context.Context, m MailboxStart) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO mbx_starts (agent, url, token, set_at) VALUES (?, ?, ?, ?)`,
		m.Agent, m.URL, m.Token, m.SetAt.Unix())
	return err
}

func (s *Store) ListMailboxStarts(ctx context.Context) ([]MailboxStart, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, url, token, set_at FROM mbx_starts ORDER BY agent`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxStart
	for rows.Next() {
		var m MailboxStart
		var at int64
		if err := rows.Scan(&m.Agent, &m.URL, &m.Token, &at); err != nil {
			return nil, err
		}
		m.SetAt = time.Unix(at, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMailboxStart forgets the start URL of an agent. A given peer stays registered without it.
func (s *Store) DeleteMailboxStart(ctx context.Context, agent string, stays *MailboxPeer) error {
	return s.mailboxTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM mbx_starts WHERE agent = ?`, agent)
		if err == nil {
			err = requireRow(res, ErrNotFound)
		}
		if err == nil && stays != nil {
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO mbx_peers (agent, title, added_at) VALUES (?, ?, ?)`, stays.Agent, stays.Title, stays.AddedAt.Unix())
		}
		return err
	})
}

// MailboxPeer is an agent that the human added on a page of the gateway.
type MailboxPeer struct {
	Agent   string
	Title   string
	AddedAt time.Time
}

// AddMailboxPeer adds an agent. It starts without access, whatever an earlier agent of that name had.
func (s *Store) AddMailboxPeer(ctx context.Context, p MailboxPeer) error {
	return s.mailboxTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mbx_peers (agent, title, added_at) VALUES (?, ?, ?)`, p.Agent, p.Title, p.AddedAt.Unix()); err != nil {
			return err
		}
		return endMailboxAccess(ctx, tx, p.Agent)
	})
}

// PutMailboxPeer changes the title of an agent. One that is known only by its start URL gets an entry.
func (s *Store) PutMailboxPeer(ctx context.Context, p MailboxPeer) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO mbx_peers (agent, title, added_at) VALUES (?, ?, ?)
		ON CONFLICT (agent) DO UPDATE SET title = excluded.title`, p.Agent, p.Title, p.AddedAt.Unix())
	return err
}

func (s *Store) ListMailboxPeers(ctx context.Context) ([]MailboxPeer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, title, added_at FROM mbx_peers ORDER BY added_at, agent`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxPeer
	for rows.Next() {
		var p MailboxPeer
		var at int64
		if err := rows.Scan(&p.Agent, &p.Title, &at); err != nil {
			return nil, err
		}
		p.AddedAt = time.Unix(at, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteMailboxPeer forgets an agent that the human added, with its start URL, its key, its
// connections and its callback hosts. Its subscriptions end with those, and its letters stay.
func (s *Store) DeleteMailboxPeer(ctx context.Context, agent string) error {
	return s.mailboxTx(ctx, func(tx *sql.Tx) error {
		var known int64
		for _, q := range []string{`DELETE FROM mbx_peers WHERE agent = ?`, `DELETE FROM mbx_starts WHERE agent = ?`} {
			res, err := tx.ExecContext(ctx, q, agent)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			known += n
		}
		if known == 0 {
			return ErrNotFound
		}
		return endMailboxAccess(ctx, tx, agent)
	})
}

func endMailboxAccess(ctx context.Context, tx *sql.Tx, agent string) error {
	for _, q := range []string{
		`UPDATE mbx_agent_keys SET revoked = 1 WHERE agent = ?`,
		`DELETE FROM mbx_connection_tokens WHERE conn_id IN (SELECT conn_id FROM mbx_connections WHERE agent = ?)`,
		`DELETE FROM mbx_connections WHERE agent = ?`,
		`DELETE FROM mbx_callback_hosts WHERE agent = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, agent); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) mailboxTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- The record of wakes ----

// MailboxWake is one attempt to start an agent.
type MailboxWake struct {
	Seq      int64
	Agent    string
	Via      string // events | post
	Cursor   int64
	LetterID string
	At       time.Time
	Outcome  string
}

// AddMailboxWake records a wake before it is sent, so that a crash cannot make it happen twice or
// go uncounted.
func (s *Store) AddMailboxWake(ctx context.Context, w MailboxWake) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO mbx_wakes (agent, via, cursor, letter_id, at, outcome) VALUES (?, ?, ?, ?, ?, ?)`,
		w.Agent, w.Via, w.Cursor, w.LetterID, w.At.Unix(), w.Outcome)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) SetMailboxWakeOutcome(ctx context.Context, seq int64, outcome string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mbx_wakes SET outcome = ? WHERE seq = ?`, outcome, seq)
	return err
}

// MailboxWakesSince counts the wakes of an agent after since, and gives the time of the last one and
// the newest position it was woken for by a plain POST.
func (s *Store) MailboxWakesSince(ctx context.Context, agent string, since time.Time) (n int, last time.Time, posted int64, err error) {
	var at int64
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FILTER (WHERE at > ?2), COALESCE(MAX(at), 0), COALESCE(MAX(cursor) FILTER (WHERE via = 'post'), 0)
		 FROM mbx_wakes WHERE agent = ?1`, agent, since.Unix()).Scan(&n, &at, &posted)
	return n, unixOrZero(at), posted, err
}

// ListMailboxWakes returns the latest wakes, newest first.
func (s *Store) ListMailboxWakes(ctx context.Context, limit int) ([]MailboxWake, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, agent, via, cursor, letter_id, at, outcome FROM mbx_wakes ORDER BY seq DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MailboxWake
	for rows.Next() {
		var w MailboxWake
		var at int64
		if err := rows.Scan(&w.Seq, &w.Agent, &w.Via, &w.Cursor, &w.LetterID, &at, &w.Outcome); err != nil {
			return nil, err
		}
		w.At = time.Unix(at, 0)
		out = append(out, w)
	}
	return out, rows.Err()
}
