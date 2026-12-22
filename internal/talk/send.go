package talk

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	queueLife  = time.Minute      // a machine that comes back later gets nothing old
	handedLife = 30 * time.Second // without word from the machine after that, nobody knows
	sendWait   = 15 * time.Second // how long the page waits in one call
	maxMessage = 32 << 10
	maxPicture = 700 << 10 // so that all of them fit into one answer that a machine reads (agent/src/images.rs)
	maxShown   = 4
)

var (
	sendRe   = regexp.MustCompile(`^[A-Za-z0-9]{20,64}$`)
	modelRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,79}$`)
	effortRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,19}$`)
)

// said answers one part of a question: with one of its choices, or with a note.
type said struct {
	ID     string `json:"id"`
	Choice string `json:"choice,omitempty"`
	Note   string `json:"note,omitempty"`
}

// sendOps are the things that change a conversation, and what each of them must carry, and nothing else.
// "queue" leaves a message that waits until the app takes it up, and "unqueue" takes it back.
var sendOps = map[string]struct{ text, item, answers, model bool }{
	"send":    {text: true, model: true},
	"stop":    {},
	"answer":  {item: true, answers: true},
	"queue":   {text: true},
	"unqueue": {item: true},
}

// A send is one message, one answer, or one request to stop. Its text and pictures are never written here: they are in RAM
// until the machine has it.
type send struct {
	ID     string `json:"id"`
	Op     string `json:"op"` // one of sendOps
	Node   string `json:"node"`
	Client string `json:"client"`
	Conv   string `json:"conversation"`
	By     string `json:"by"` // the name of the passkey
	Chars  int    `json:"chars"`
	Images int    `json:"images,omitempty"`
	At     int64  `json:"at"`
	// "queued" | "handed" | "submitted" | "refused" | "expired" | "cancelled" | "unknown"
	State string `json:"state"`
	Why   string `json:"why,omitempty"`
	Next  string `json:"next,omitempty"` // the conversation that took the place of this one
}

const sendTable = `
CREATE TABLE IF NOT EXISTS sends (
  id TEXT PRIMARY KEY, session BLOB NOT NULL, key TEXT NOT NULL, op TEXT NOT NULL, node TEXT NOT NULL,
  client TEXT NOT NULL, conversation TEXT NOT NULL, chars INTEGER NOT NULL, at INTEGER NOT NULL,
  handed_at INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'queued', why TEXT NOT NULL DEFAULT '');`

const sendColumns = `SELECT s.id, s.op, s.node, s.client, s.conversation, coalesce(p.name, ''), s.chars, s.images, s.at, s.handed_at,
	s.state, s.why, s.next FROM sends s LEFT JOIN passkeys p ON p.id = s.key `

// shown turns silence into a word: time alone ends what is queued or handed.
func (s *store) shown(scan func(...any) error) (send, error) {
	var v send
	var handed int64
	err := scan(&v.ID, &v.Op, &v.Node, &v.Client, &v.Conv, &v.By, &v.Chars, &v.Images, &v.At, &handed, &v.State, &v.Why, &v.Next)
	now := s.now().UnixMilli()
	switch {
	case v.State == "queued" && now-v.At > queueLife.Milliseconds():
		v.State = "expired"
	case v.State == "handed" && now-handed > handedLife.Milliseconds():
		v.State = "unknown"
	}
	return v, err
}

func (s *store) send(id string) (send, error) {
	v, err := s.shown(s.db.QueryRow(sendColumns+`WHERE s.id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		err = errUnknown
	}
	return v, err
}

func (s *store) sends() ([]send, error) {
	rows, err := s.db.Query(sendColumns + `ORDER BY s.at DESC, s.rowid DESC LIMIT 20`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []send{}
	for rows.Next() {
		v, err := s.shown(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// accept writes a send down. It says false for an ID that is known already, whatever it carries now.
func (s *store) accept(v *session, r *request, node string) (fresh bool, err error) {
	chars := utf8.RuneCountInString(r.Text)
	for _, a := range r.Answers {
		chars += utf8.RuneCountInString(a.Choice + a.Note)
	}
	err = s.tx(func(tx *sql.Tx, now int64) error {
		if err := run(tx, `DELETE FROM sends WHERE at < ?`, now-(90*24*time.Hour).Milliseconds()); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO sends (id, session, key, op, node, client, conversation, chars, images, at)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, r.ID, v.hash, v.Key, r.Op, node, r.Client, r.Conv, chars, len(r.Images), now)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		fresh = n == 1
		return nil
	})
	return fresh, err
}

// claim is the one moment in which a send leaves for its machine. It succeeds at most once, in
// time, and only while the browser that sent it is still signed in.
func (s *store) claim(id string) bool {
	now := s.now().UnixMilli()
	r, err := s.db.Exec(`UPDATE sends SET state = 'handed', handed_at = ? WHERE id = ? AND state = 'queued' AND at >= ?
		AND EXISTS (SELECT 1 FROM sessions x JOIN passkeys p ON p.id = x.key
			WHERE x.hash = sends.session AND x.created_at > ? AND p.revoked_at = 0)`,
		now, id, now-queueLife.Milliseconds(), now-sessionLife.Milliseconds())
	if err != nil {
		return false
	}
	n, _ := r.RowsAffected()
	return n == 1
}

// settle takes the word of the machine that was handed the send, also when it comes late.
func (s *store) settle(id, node, state, why, next string) error {
	if r := []rune(why); len(r) > 300 {
		why = string(r[:300])
	}
	_, err := s.db.Exec(`UPDATE sends SET state = ?, why = ?, next = ? WHERE id = ? AND node = ? AND state = 'handed'`, state, why, next, id, node)
	return err
}

// withdraw cancels what has not left yet.
func withdraw(tx *sql.Tx, where string, arg any) error {
	return run(tx, `UPDATE sends SET state = 'cancelled' WHERE state = 'queued' AND `+where, arg)
}

// outcome reads the answer of a machine. An error means that nothing was sent; an answer that
// makes no sense leaves the send "handed", which soon reads "unknown".
func outcome(a answer) (state, why, next string, ok bool) {
	if a.Problem != nil {
		return "refused", a.Problem.Why, "", true
	}
	var v struct {
		Outcome string `json:"outcome"`
		Why     string `json:"why"`
		Next    string `json:"next"`
	}
	if json.Unmarshal(a.OK, &v) != nil || (v.Outcome != "submitted" && v.Outcome != "unknown") {
		return "", "", "", false
	}
	if !convRe.MatchString(v.Next) {
		v.Next = "" // it becomes an address
	}
	return v.Outcome, v.Why, v.Next, true
}

// sendTo serves everything in sendOps. The same ID again gets the result of the first.
func (s *Service) sendTo(op string) handler {
	must := sendOps[op]
	return func(w http.ResponseWriter, r *http.Request, v *session) (any, error) {
		in, err := read[struct {
			ID   string `json:"id"`
			Text string `json:"text"`
			Seen string `json:"seen"`
			Busy bool   `json:"busy"`
			// The question that is answered, with one entry for each of its parts, or the message that waits.
			Question string `json:"question"`
			Waiting  string `json:"waiting"`
			Answers  []said `json:"answers"`
			Model    string `json:"model"`
			Effort   string `json:"effort"`
			// In base64.
			Images [][]byte `json:"images"`
		}](w, r, 256<<10+maxShown*maxPicture/3*4)
		if err != nil {
			return nil, err
		}
		node := r.PathValue("node")
		q := request{ID: in.ID, Op: op, Client: r.PathValue("client"), Conv: r.PathValue("conversation"), Turn: in.Seen, Busy: in.Busy, Text: in.Text,
			Item: in.Question + in.Waiting, Answers: in.Answers, Model: in.Model, Effort: in.Effort, Images: in.Images}
		size := len(q.Text)
		for _, a := range q.Answers {
			size += len(a.ID) + len(a.Choice) + len(a.Note)
		}
		switch {
		case !nameRe.MatchString(node), !nameRe.MatchString(q.Client), !convRe.MatchString(q.Conv):
			return nil, errUnknown
		case !sendRe.MatchString(q.ID), !itemRe.MatchString(q.Turn), !must.text && (q.Text != "" || len(q.Images) > 0),
			in.Question != "" && !must.answers, in.Waiting != "" && must.answers,
			must.item != (q.Item != ""), must.answers != (len(q.Answers) > 0), q.Item != "" && !itemRe.MatchString(q.Item),
			q.Model != "" && (!must.model || q.Busy || !modelRe.MatchString(q.Model)), q.Effort != "" && (q.Model == "" || !effortRe.MatchString(q.Effort)):
			return nil, fail(http.StatusBadRequest, "要求の形式が正しくありません")
		case must.text && strings.TrimSpace(q.Text) == "" && len(q.Images) == 0:
			return nil, fail(http.StatusBadRequest, "文章が空です")
		case size > maxMessage:
			return nil, fail(http.StatusRequestEntityTooLarge, "文章が長すぎます（32 KiB まで）")
		case len(q.Images) > maxShown:
			return nil, fail(http.StatusRequestEntityTooLarge, "画像は一度に 4 枚までです")
		}
		for _, i := range q.Images { // the page draws every picture anew, always as JPEG
			if len(i) > maxPicture || http.DetectContentType(i) != "image/jpeg" {
				return nil, fail(http.StatusBadRequest, "画像が大きすぎるか、形式が正しくありません")
			}
		}
		if known, err := s.store.send(q.ID); err == nil {
			return known, nil
		} else if !errors.Is(err, errUnknown) {
			return nil, err
		}
		// Before anything is written: to a machine that is away, nothing is sent.
		if !s.broker.online(node) {
			return nil, errOffline
		}
		fresh, err := s.store.accept(v, &q, node)
		if err != nil {
			return nil, err
		}
		if fresh {
			q.claim = func() bool { return s.store.claim(q.ID) }
			s.broker.deliver(r.Context(), node, &q)
		}
		return s.store.send(q.ID)
	}
}

// answered passes on what a machine says. A send is settled even if nobody waits for it any more.
func (s *Service) answered(node, id string, a answer) (bool, error) {
	if state, why, next, ok := outcome(a); ok {
		if err := s.store.settle(id, node, state, why, next); err != nil {
			return false, err
		}
	}
	return s.broker.answered(node, id, a), nil
}
