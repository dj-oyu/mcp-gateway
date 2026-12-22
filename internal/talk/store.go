package talk

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	sessionLife  = 12 * time.Hour
	verifyWindow = 5 * time.Minute
	codeLife     = 10 * time.Minute

	codePasskey = "passkey"
	codeNode    = "node"

	// approvedBy of what a code from the gateway host allowed.
	byConsole = "console"
)

var (
	errCode    = errors.New("コードが違うか、使用済みか、期限切れです")
	errSession = errors.New("ログインし直してください")
	errStale   = errors.New("パスキーでもう一度確認してください")
	errUnknown = errors.New("見つかりません")
)

// store is the only state on disk. No conversation is ever written here.
type store struct {
	db  *sql.DB
	now func() time.Time
}

type passkey struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ApprovedBy string `json:"approved_by"`
	Synced     bool   `json:"synced"`
	CreatedAt  int64  `json:"created_at"`
	UsedAt     int64  `json:"used_at"`
}

type node struct {
	Name     string `json:"name"`
	Label    string `json:"label"` // what the user calls it, if not by its name
	JoinedAt int64  `json:"joined_at"`
	SeenAt   int64  `json:"seen_at"`
	Online   bool   `json:"online"`

	Version *version `json:"version,omitempty"` // nil until it has called
}

type event struct {
	At     int64  `json:"at"`
	What   string `json:"what"`
	Detail string `json:"detail"`
}

type session struct {
	hash       []byte
	Key        string
	VerifiedAt time.Time
	EndsAt     time.Time
}

func openStore(path string, now func() time.Time) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Opened first, so that SQLite inherits the mode for its other files.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	dsn := "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath() +
		"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS passkeys (
  id TEXT PRIMARY KEY, pub BLOB NOT NULL, count INTEGER NOT NULL, name TEXT NOT NULL, synced INTEGER NOT NULL,
  approved_by TEXT NOT NULL, created_at INTEGER NOT NULL, used_at INTEGER NOT NULL, revoked_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS sessions (
  hash BLOB PRIMARY KEY, key TEXT NOT NULL, created_at INTEGER NOT NULL, verified_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS codes (
  hash BLOB PRIMARY KEY, kind TEXT NOT NULL, node TEXT NOT NULL, approved_by TEXT NOT NULL, ends_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS nodes (
  name TEXT PRIMARY KEY, key_hash BLOB NOT NULL UNIQUE, joined_at INTEGER NOT NULL, seen_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS events (at INTEGER NOT NULL, what TEXT NOT NULL, detail TEXT NOT NULL);` + sendTable)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("talk store: %w", err)
	}
	for _, c := range [][3]string{ // added later
		{"nodes", "label", `TEXT NOT NULL DEFAULT ''`},
		{"sends", "images", `INTEGER NOT NULL DEFAULT 0`},
		{"sends", "next", `TEXT NOT NULL DEFAULT ''`},
	} {
		var there bool
		err = db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, c[0], c[1]).Scan(&there)
		if err == nil && !there {
			_, err = db.Exec(`ALTER TABLE ` + c[0] + ` ADD COLUMN ` + c[1] + ` ` + c[2])
		}
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("talk store: %w", err)
		}
	}
	return &store{db: db, now: now}, nil
}

func (s *store) tx(f func(tx *sql.Tx, now int64) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := f(tx, s.now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func run(tx *sql.Tx, q string, args ...any) error {
	_, err := tx.Exec(q, args...)
	return err
}

// note keeps what a human should be able to look up later.
func note(tx *sql.Tx, now int64, what, detail string) error {
	if err := run(tx, `INSERT INTO events VALUES (?,?,?)`, now, what, detail); err != nil {
		return err
	}
	return run(tx, `DELETE FROM events WHERE at < ?`, now-(90*24*time.Hour).Milliseconds())
}

func hashOf(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// plainCode undoes what typing by hand adds to a code.
func plainCode(code string) string {
	return strings.NewReplacer("-", "", " ", "").Replace(strings.ToUpper(strings.TrimSpace(code)))
}

// newCode makes a one-time code of 50 bits, short enough to type. Wrong guesses are limited to a
// few per minute. From the console there is one at a time.
func (s *store) newCode(kind, nodeName, by string) (string, time.Time, error) {
	code := rand.Text()[:10]
	ends := s.now().Add(codeLife)
	err := s.tx(func(tx *sql.Tx, now int64) error {
		if err := run(tx, `DELETE FROM codes WHERE ends_at <= ?`, now); err != nil {
			return err
		}
		if by == byConsole {
			if err := run(tx, `DELETE FROM codes WHERE approved_by = ?`, by); err != nil {
				return err
			}
		}
		return run(tx, `INSERT INTO codes VALUES (?,?,?,?,?)`, hashOf(code), kind, nodeName, by, ends.UnixMilli())
	})
	return code[:5] + "-" + code[5:], ends, err
}

func (s *store) codeWorks(kind string, hash []byte) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM codes WHERE hash = ? AND kind = ? AND ends_at > ?`,
		hash, kind, s.now().UnixMilli()).Scan(&n)
	return err == nil && n == 1
}

// useCode takes the code away in the same transaction as what it allows.
func useCode(tx *sql.Tx, now int64, kind string, hash []byte) (nodeName, by string, err error) {
	err = tx.QueryRow(`DELETE FROM codes WHERE hash = ? AND kind = ? AND ends_at > ? RETURNING node, approved_by`,
		hash, kind, now).Scan(&nodeName, &by)
	if errors.Is(err, sql.ErrNoRows) {
		err = errCode
	}
	return nodeName, by, err
}

func startSession(tx *sql.Tx, now int64, key string) (string, error) {
	if err := run(tx, `DELETE FROM sessions WHERE created_at <= ?`, now-sessionLife.Milliseconds()); err != nil {
		return "", err
	}
	token := rand.Text() + rand.Text()
	return token, run(tx, `INSERT INTO sessions VALUES (?,?,?,?)`, hashOf(token), key, now, now)
}

func (s *store) addPasskey(codeHash []byte, c credential, name string) (token string, err error) {
	id := b64.EncodeToString(c.id)
	err = s.tx(func(tx *sql.Tx, now int64) error {
		_, by, err := useCode(tx, now, codePasskey, codeHash)
		if err != nil {
			return err
		}
		var known int
		if err := tx.QueryRow(`SELECT count(*) FROM passkeys WHERE id = ?`, id).Scan(&known); err != nil {
			return err
		}
		if known > 0 {
			return refuse("登録済み")
		}
		if err := run(tx, `INSERT INTO passkeys VALUES (?,?,?,?,?,?,?,?,0)`,
			id, c.pub, c.count, name, c.synced, by, now, now); err != nil {
			return err
		}
		if err := note(tx, now, "passkey_added", name); err != nil {
			return err
		}
		token, err = startSession(tx, now, id)
		return err
	})
	return token, err
}

func (s *store) passkeyPub(id string) ([]byte, error) {
	var pub []byte
	err := s.db.QueryRow(`SELECT pub FROM passkeys WHERE id = ? AND revoked_at = 0`, id).Scan(&pub)
	if errors.Is(err, sql.ErrNoRows) {
		err = refuse("登録されていません")
	}
	return pub, err
}

// usePasskey records a verified assertion. With a session it confirms that one, else it starts one.
func (s *store) usePasskey(id string, count uint32, current *session) (token string, err error) {
	err = s.tx(func(tx *sql.Tx, now int64) error {
		// A counter that does not grow means that the key was copied. Synced passkeys always say 0.
		r, err := tx.Exec(`UPDATE passkeys SET count = ?, used_at = ?
			WHERE id = ? AND revoked_at = 0 AND (? > count OR (? = 0 AND count = 0))`, count, now, id, count, count)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n != 1 {
			return refuse("失効済みか、複製の疑い")
		}
		if current == nil {
			token, err = startSession(tx, now, id)
			return err
		}
		r, err = tx.Exec(`UPDATE sessions SET verified_at = ? WHERE hash = ? AND key = ?`, now, current.hash, id)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n != 1 {
			return refuse("ログインしたパスキーと違います")
		}
		return nil
	})
	return token, err
}

func (s *store) session(token string) (*session, error) {
	v := session{hash: hashOf(token)}
	var created, verified int64
	err := s.db.QueryRow(`SELECT s.key, s.created_at, s.verified_at FROM sessions s JOIN passkeys p ON p.id = s.key
		WHERE s.hash = ? AND p.revoked_at = 0`, v.hash).Scan(&v.Key, &created, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errSession
	}
	if err != nil {
		return nil, err
	}
	v.VerifiedAt, v.EndsAt = time.UnixMilli(verified), time.UnixMilli(created).Add(sessionLife)
	if !s.now().Before(v.EndsAt) {
		return nil, errSession
	}
	return &v, nil
}

func (s *store) fresh(v *session) bool { return s.now().Sub(v.VerifiedAt) <= verifyWindow }

func (s *store) signOut(v *session) error {
	return s.tx(func(tx *sql.Tx, _ int64) error {
		return errors.Join(withdraw(tx, `session = ?`, v.hash), run(tx, `DELETE FROM sessions WHERE hash = ?`, v.hash))
	})
}

// revokePasskeys ends one passkey, or all for "". What it approved and nobody used yet ends too.
func (s *store) revokePasskeys(id string) error {
	return s.tx(func(tx *sql.Tx, now int64) error {
		r, err := tx.Exec(`UPDATE passkeys SET revoked_at = ? WHERE revoked_at = 0 AND (id = ? OR ? = '')`, now, id, id)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 && id != "" {
			return errUnknown
		}
		if err := run(tx, `DELETE FROM sessions WHERE key = ? OR ? = ''`, id, id); err != nil {
			return err
		}
		if err := withdraw(tx, `session NOT IN (SELECT hash FROM sessions) AND ?`, 1); err != nil {
			return err
		}
		if err := run(tx, `DELETE FROM codes WHERE approved_by = ? OR ? = ''`, id, id); err != nil {
			return err
		}
		name := "すべて"
		if id != "" {
			if err := tx.QueryRow(`SELECT name FROM passkeys WHERE id = ?`, id).Scan(&name); err != nil {
				return err
			}
		}
		return note(tx, now, "passkey_revoked", name)
	})
}

// joinNode gives the machine that brings the code the name chosen when the code was made.
func (s *store) joinNode(codeHash []byte) (name, key string, err error) {
	key = rand.Text() + rand.Text()
	err = s.tx(func(tx *sql.Tx, now int64) error {
		var err error
		if name, _, err = useCode(tx, now, codeNode, codeHash); err != nil {
			return err
		}
		if err := run(tx, `INSERT INTO nodes (name, key_hash, joined_at, seen_at) VALUES (?,?,?,0)
			ON CONFLICT (name) DO UPDATE SET key_hash = excluded.key_hash, joined_at = excluded.joined_at, seen_at = 0`, name, hashOf(key), now); err != nil {
			return err
		}
		if err := withdraw(tx, `node = ?`, name); err != nil { // meant for the machine before it
			return err
		}
		return note(tx, now, "node_joined", name)
	})
	return name, key, err
}

func (s *store) nodeOf(key string) (string, error) {
	var name string
	err := s.db.QueryRow(`SELECT name FROM nodes WHERE key_hash = ?`, hashOf(key)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		err = errUnknown
	}
	return name, err
}

func (s *store) sawNode(name string) error {
	_, err := s.db.Exec(`UPDATE nodes SET seen_at = ? WHERE name = ?`, s.now().UnixMilli(), name)
	return err
}

// labelNode says what the pages call a machine; "" goes back to its name. Two that look alike would
// let a reply go to the wrong one.
func (s *store) labelNode(name, label string) error {
	label = strings.Join(strings.Fields(label), " ")
	if utf8.RuneCountInString(label) > 24 || strings.ContainsFunc(label, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return fail(http.StatusBadRequest, "表示名は 24 文字までで、特殊な文字は使えません")
	}
	if label == name {
		label = ""
	}
	return s.tx(func(tx *sql.Tx, now int64) error {
		nodes, err := nodesIn(tx)
		if err != nil {
			return err
		}
		known := false
		for _, n := range nodes {
			if n.Name == name {
				known = true
			} else if label != "" && (strings.EqualFold(label, n.Name) || strings.EqualFold(label, n.Label)) {
				return fail(http.StatusBadRequest, "その名前は、ほかの機器が使っています")
			}
		}
		if !known {
			return errUnknown
		}
		if err := run(tx, `UPDATE nodes SET label = ? WHERE name = ?`, label, name); err != nil {
			return err
		}
		return note(tx, now, "node_labelled", strings.TrimSuffix(name+" → "+label, " → "))
	})
}

func (s *store) removeNode(name string) error {
	return s.tx(func(tx *sql.Tx, now int64) error {
		r, err := tx.Exec(`DELETE FROM nodes WHERE name = ?`, name)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return errUnknown
		}
		if err := withdraw(tx, `node = ?`, name); err != nil {
			return err
		}
		return note(tx, now, "node_removed", name)
	})
}

type querier interface {
	Query(q string, args ...any) (*sql.Rows, error)
}

func all[T any](db querier, q string, dest func(*T) []any) ([]T, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []T{}
	for rows.Next() {
		var v T
		if err := rows.Scan(dest(&v)...); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *store) passkeys() ([]passkey, error) {
	return all(s.db, `SELECT p.id, p.name, coalesce(a.name, ''), p.synced, p.created_at, p.used_at
		FROM passkeys p LEFT JOIN passkeys a ON a.id = p.approved_by WHERE p.revoked_at = 0 ORDER BY p.created_at, p.rowid`,
		func(p *passkey) []any {
			return []any{&p.ID, &p.Name, &p.ApprovedBy, &p.Synced, &p.CreatedAt, &p.UsedAt}
		})
}

func (s *store) nodes() ([]node, error) { return nodesIn(s.db) }

func nodesIn(db querier) ([]node, error) {
	return all(db, `SELECT name, label, joined_at, seen_at FROM nodes ORDER BY name`,
		func(n *node) []any { return []any{&n.Name, &n.Label, &n.JoinedAt, &n.SeenAt} })
}

func (s *store) events() ([]event, error) {
	return all(s.db, `SELECT at, what, detail FROM events ORDER BY at DESC, rowid DESC LIMIT 20`,
		func(e *event) []any { return []any{&e.At, &e.What, &e.Detail} })
}
