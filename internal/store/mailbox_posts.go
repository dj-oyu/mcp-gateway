package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Errors of the bulletin board (docs/spec/08-agent-mailbox.md §9).
var (
	ErrPostVersion = errors.New("store: the post was changed since that version")
	ErrPostsFull   = errors.New("store: too many posts")
)

// PostTitleTaken refuses a second post about the same thing.
type PostTitleTaken struct{ PostID string }

func (e *PostTitleTaken) Error() string { return "store: a post with this title exists" }

// mailboxPostsSchemaSQL implements docs/spec/08-agent-mailbox.md §9. What the human writes has tables
// of its own, which no function for agents writes to.
const mailboxPostsSchemaSQL = `
CREATE TABLE IF NOT EXISTS mbx_posts (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    post_id TEXT NOT NULL UNIQUE,
    title_key TEXT NOT NULL UNIQUE,
    version INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS mbx_post_versions (
    post_id TEXT NOT NULL,
    version INTEGER NOT NULL,
    author TEXT NOT NULL,
    title TEXT NOT NULL,
    body TEXT, -- NULL once it is too old to be kept
    at INTEGER NOT NULL,
    client TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (post_id, version)
);
CREATE INDEX IF NOT EXISTS mbx_post_versions_by_time ON mbx_post_versions(author, at);

CREATE TABLE IF NOT EXISTS mbx_post_corrections (
    post_id TEXT PRIMARY KEY,
    about_version INTEGER NOT NULL,
    body TEXT NOT NULL,
    at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS mbx_announcements (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    announcement_id TEXT NOT NULL UNIQUE,
    body TEXT NOT NULL,
    at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS mbx_announcement_shown (
    announcement_id TEXT NOT NULL,
    agent TEXT NOT NULL,
    times INTEGER NOT NULL,
    confirmed INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (announcement_id, agent)
);
`

// addPostClient brings a board from before posts had a client up to date. An older gateway still works
// with the column: it names those that it writes.
func addPostClient(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('mbx_post_versions') WHERE name = 'client'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := db.Exec(`ALTER TABLE mbx_post_versions ADD COLUMN client TEXT NOT NULL DEFAULT ''`)
	return err
}

// PostVersion says who changed a post, and when.
type PostVersion struct {
	Version int
	Author  string
	Client  string // the connection that chose Author itself; empty: Author is a registered name
	Title   string
	Body    string
	Kept    bool // false: Body is gone
	At      time.Time
}

// Correction is what the human says about a post.
type Correction struct {
	AboutVersion int // the version that the human had read
	Body         string
	At           time.Time
}

// Post is one topic of the board, at one of its versions.
type Post struct {
	PostID string
	PostVersion
	Current    int // the newest version
	CreatedAt  time.Time
	Correction *Correction
	History    []PostVersion // newest first, without the bodies; only where a single post is returned
}

// PostDraft is a validated post that has not been stored yet.
type PostDraft struct {
	PostID  string // empty starts a new post
	Version int    // the version that the author had read and changes
	Author  string
	Client  string // as in PostVersion
	Title   string // empty keeps the title
	Body    string
	// Edit makes the new text out of the newest one, instead of Body. Then Version may be 0.
	Edit func(body string) (string, error)
}

type PostLimits struct {
	PerHour, PerDay int // versions per registered author, or per connection that names itself
	Posts           int
	Bodies          int // versions of a post whose text is kept
}

// Announcement is pinned by the human on top of the board.
type Announcement struct {
	ID   string
	Body string
	At   time.Time
	Seen []AnnouncementShown // only for the human
}

type AnnouncementShown struct {
	Agent     string
	Times     int
	Confirmed bool
}

const postColumns = `p.post_id, p.version, p.created_at, v.version, v.author, v.client, v.title, v.body, v.at, c.about_version, c.body, c.at
	FROM mbx_posts p JOIN mbx_post_versions v ON v.post_id = p.post_id
	LEFT JOIN mbx_post_corrections c ON c.post_id = p.post_id`

func scanPost(scan func(...any) error) (Post, error) {
	var p Post
	var created, at int64
	var body, corrected sql.NullString
	var about, correctedAt sql.NullInt64
	if err := scan(&p.PostID, &p.Current, &created, &p.Version, &p.Author, &p.Client, &p.Title, &body, &at, &about, &corrected, &correctedAt); err != nil {
		return Post{}, err
	}
	p.Body, p.Kept = body.String, body.Valid
	p.CreatedAt, p.At = time.Unix(created, 0), time.Unix(at, 0)
	if corrected.Valid {
		p.Correction = &Correction{int(about.Int64), corrected.String, time.Unix(correctedAt.Int64, 0)}
	}
	return p, nil
}

func getPost(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, where string, args ...any) (Post, error) {
	p, err := scanPost(q.QueryRowContext(ctx, `SELECT `+postColumns+` WHERE `+where, args...).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return p, err
}

func postTitleKey(title string) string {
	return strings.ToLower(strings.Join(strings.Fields(title), " "))
}

// WritePost starts a post, or replaces the text of one. A change is accepted only from someone who
// had read the newest version, or as an edit of it, so nothing is lost when two agents write at the
// same time. The same write again returns the stored post with created = false.
func (s *Store) WritePost(ctx context.Context, d PostDraft, now time.Time, lim PostLimits) (p Post, created bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Post{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireMailboxRunningTx(ctx, tx); err != nil {
		return Post{}, false, err
	}
	if d.PostID == "" {
		p, err = getPost(ctx, tx, `v.version = p.version AND p.title_key = ?`, postTitleKey(d.Title))
		if err == nil {
			mine := p.Author == d.Author && p.Client == d.Client
			if p.Current == 1 && mine && p.Body == d.Body {
				return p, false, nil
			}
			return Post{}, false, &PostTitleTaken{p.PostID}
		}
		if !errors.Is(err, ErrNotFound) {
			return Post{}, false, err
		}
	} else {
		if p, err = getPost(ctx, tx, `v.version = p.version AND p.post_id = ?`, d.PostID); err != nil {
			return Post{}, false, err
		}
		if d.Title == "" {
			d.Title = p.Title
		}
		mine := p.Author == d.Author && p.Client == d.Client
		if d.Edit != nil {
			if d.Version == 0 {
				d.Version = p.Current
			}
			if mine && p.Current > 1 {
				before, err := getPost(ctx, tx, `v.version = p.version - 1 AND p.post_id = ?`, d.PostID)
				if err != nil {
					return Post{}, false, err
				}
				if again, err := d.Edit(before.Body); err == nil && before.Kept && again == p.Body && d.Title == p.Title {
					return p, false, nil
				}
			}
			if d.Body, err = d.Edit(p.Body); err != nil {
				return Post{}, false, err
			}
		}
		same := p.Title == d.Title && p.Body == d.Body
		if same && (d.Version == p.Current || (d.Version == p.Current-1 && mine)) {
			return p, false, nil
		}
		if d.Version != p.Current {
			return Post{}, false, ErrPostVersion
		}
		var other string
		err = tx.QueryRowContext(ctx, `SELECT post_id FROM mbx_posts WHERE title_key = ? AND post_id <> ?`, postTitleKey(d.Title), d.PostID).Scan(&other)
		if err == nil {
			return Post{}, false, &PostTitleTaken{other}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Post{}, false, err
		}
	}

	// Another name does not give a connection more to write.
	for _, w := range []struct {
		window time.Duration
		limit  int
	}{{time.Hour, lim.PerHour}, {24 * time.Hour, lim.PerDay}} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mbx_post_versions WHERE client = ?1 AND (?1 <> '' OR author = ?2) AND at > ?3`,
			d.Client, d.Author, now.Add(-w.window).Unix()).Scan(&n); err != nil {
			return Post{}, false, err
		}
		if n >= w.limit {
			return Post{}, false, ErrMailboxRateLimit
		}
	}

	version := d.Version + 1
	if d.PostID == "" {
		version = 1
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mbx_posts`).Scan(&n); err != nil {
			return Post{}, false, err
		}
		if n >= lim.Posts {
			return Post{}, false, ErrPostsFull
		}
		if d.PostID, err = mailboxID("brd_"); err != nil {
			return Post{}, false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mbx_posts (post_id, title_key, version, created_at) VALUES (?, ?, 1, ?)`,
			d.PostID, postTitleKey(d.Title), now.Unix())
	} else {
		var res sql.Result
		// The version is in the condition too, whatever was read above.
		res, err = tx.ExecContext(ctx, `UPDATE mbx_posts SET version = ?, title_key = ? WHERE post_id = ? AND version = ?`,
			version, postTitleKey(d.Title), d.PostID, d.Version)
		if err == nil {
			err = requireRow(res, ErrPostVersion)
		}
	}
	if err != nil {
		return Post{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mbx_post_versions (post_id, version, author, client, title, body, at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		d.PostID, version, d.Author, d.Client, d.Title, d.Body, now.Unix()); err != nil {
		return Post{}, false, err
	}
	// Who wrote when stays; only the oldest texts go.
	if _, err := tx.ExecContext(ctx, `UPDATE mbx_post_versions SET body = NULL WHERE post_id = ? AND version <= ? AND body IS NOT NULL`,
		d.PostID, version-lim.Bodies); err != nil {
		return Post{}, false, err
	}
	if p, err = getPost(ctx, tx, `v.version = p.version AND p.post_id = ?`, d.PostID); err != nil {
		return Post{}, false, err
	}
	return p, true, tx.Commit()
}

// GetPost returns a post with its history; version 0 is the newest one.
func (s *Store) GetPost(ctx context.Context, id string, version int) (Post, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Post{}, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := getPost(ctx, tx, `p.post_id = ?1 AND v.version = CASE ?2 WHEN 0 THEN p.version ELSE ?2 END`, id, version)
	if err != nil {
		return Post{}, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT version, author, client, title, body IS NOT NULL, at FROM mbx_post_versions WHERE post_id = ? ORDER BY version DESC LIMIT 50`, id)
	if err != nil {
		return Post{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var h PostVersion
		var at int64
		if err := rows.Scan(&h.Version, &h.Author, &h.Client, &h.Title, &h.Kept, &at); err != nil {
			return Post{}, err
		}
		h.At = time.Unix(at, 0)
		p.History = append(p.History, h)
	}
	return p, rows.Err()
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// ListPosts returns a part of the posts that contain all the words, last changed first, and how many
// there are in all.
func (s *Store) ListPosts(ctx context.Context, words []string, offset, limit int) (out []Post, total int, err error) {
	where, args := ` WHERE v.version = p.version`, []any{}
	for _, w := range words {
		where += ` AND (v.title LIKE ? ESCAPE '\' OR v.body LIKE ? ESCAPE '\' OR c.body LIKE ? ESCAPE '\')`
		like := "%" + likeEscaper.Replace(w) + "%"
		args = append(args, like, like, like)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+postColumns+where+` ORDER BY MAX(v.at, COALESCE(c.at, 0)) DESC, p.seq DESC`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if total++; total <= offset || total > offset+limit {
			continue
		}
		p, err := scanPost(rows.Scan)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// ---- The human's side ----

// DeletePost removes a post with its history and its correction.
func (s *Store) DeletePost(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM mbx_posts WHERE post_id = ?`, id)
		if err == nil {
			err = requireRow(res, ErrNotFound)
		}
		for _, table := range []string{"mbx_post_versions", "mbx_post_corrections"} {
			if err == nil {
				_, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE post_id = ?`, id)
			}
		}
		return err
	})
}

// SetCorrection attaches the human's correction, or replaces it.
func (s *Store) SetCorrection(ctx context.Context, id string, about int, body string, now time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO mbx_post_corrections (post_id, about_version, body, at)
		 SELECT post_id, ?2, ?3, ?4 FROM mbx_posts WHERE post_id = ?1 AND ?2 BETWEEN 1 AND version
		 ON CONFLICT (post_id) DO UPDATE SET about_version = excluded.about_version, body = excluded.body, at = excluded.at`,
		id, about, body, now.Unix())
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

func (s *Store) DeleteCorrection(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mbx_post_corrections WHERE post_id = ?`, id)
	if err != nil {
		return err
	}
	return requireRow(res, ErrNotFound)
}

// AddAnnouncement pins a text of the human, unless there are limit already.
func (s *Store) AddAnnouncement(ctx context.Context, body string, now time.Time, limit int) error {
	id, err := mailboxID("ann_")
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO mbx_announcements (announcement_id, body, at)
		 SELECT ?, ?, ? WHERE (SELECT COUNT(*) FROM mbx_announcements) < ?`, id, body, now.Unix(), limit)
	if err != nil {
		return err
	}
	return requireRow(res, ErrPostsFull)
}

func (s *Store) DeleteAnnouncement(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM mbx_announcements WHERE announcement_id = ?`, id)
		if err == nil {
			err = requireRow(res, ErrNotFound)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM mbx_announcement_shown WHERE announcement_id = ?`, id)
		}
		return err
	})
}

// ListAnnouncements returns every pinned text, newest first, with who has got it.
func (s *Store) ListAnnouncements(ctx context.Context) ([]Announcement, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.announcement_id, a.body, a.at, s.agent, s.times, s.confirmed FROM mbx_announcements a
		 LEFT JOIN mbx_announcement_shown s ON s.announcement_id = a.announcement_id ORDER BY a.seq DESC, s.agent`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Announcement
	for rows.Next() {
		var a Announcement
		var at int64
		var agent sql.NullString
		var times sql.NullInt64
		var confirmed sql.NullBool
		if err := rows.Scan(&a.ID, &a.Body, &at, &agent, &times, &confirmed); err != nil {
			return nil, err
		}
		a.At = time.Unix(at, 0)
		if len(out) == 0 || out[len(out)-1].ID != a.ID {
			out = append(out, a)
		}
		if agent.Valid {
			last := &out[len(out)-1]
			last.Seen = append(last.Seen, AnnouncementShown{agent.String, int(times.Int64), confirmed.Bool})
		}
	}
	return out, rows.Err()
}

// DueAnnouncements returns what the agent should get with its next answer: what it has not confirmed,
// and was shown fewer than times.
func (s *Store) DueAnnouncements(ctx context.Context, agent string, times int) ([]Announcement, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.announcement_id, a.body, a.at FROM mbx_announcements a
		 LEFT JOIN mbx_announcement_shown s ON s.announcement_id = a.announcement_id AND s.agent = ?
		 WHERE s.agent IS NULL OR (s.confirmed = 0 AND s.times < ?) ORDER BY a.seq DESC`, agent, times)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Announcement
	for rows.Next() {
		var a Announcement
		var at int64
		if err := rows.Scan(&a.ID, &a.Body, &at); err != nil {
			return nil, err
		}
		a.At = time.Unix(at, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkAnnouncement notes that the agent was given an announcement, or that it confirmed having read it.
// It does nothing for one that is not pinned any more.
func (s *Store) MarkAnnouncement(ctx context.Context, agent, id string, confirmed bool) error {
	shown := 1
	if confirmed {
		shown = 0
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO mbx_announcement_shown (announcement_id, agent, times, confirmed)
		 SELECT announcement_id, ?2, ?3, ?4 FROM mbx_announcements WHERE announcement_id = ?1
		 ON CONFLICT (announcement_id, agent) DO UPDATE SET
			times = times + excluded.times, confirmed = MAX(confirmed, excluded.confirmed)`,
		id, agent, shown, confirmed)
	return err
}

func (s *Store) inTx(ctx context.Context, do func(*sql.Tx) error) error {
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
