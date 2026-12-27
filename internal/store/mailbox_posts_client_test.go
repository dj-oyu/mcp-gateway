package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A board from before self-chosen names keeps its posts, and an older gateway can still write on a
// board that has them, which is what happens after a rollback.
func TestOldBoardGetsTheClientColumn(t *testing.T) {
	ctx, path, now := context.Background(), filepath.Join(t.TempDir(), "gw.db"), time.Unix(5000, 0)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	const oldWrite = `INSERT INTO mbx_post_versions (post_id, version, author, title, body, at) VALUES (?, ?, 'muse', 'old', 'b', 1)`
	for _, q := range []string{
		`CREATE TABLE mbx_posts (seq INTEGER PRIMARY KEY AUTOINCREMENT, post_id TEXT NOT NULL UNIQUE, title_key TEXT NOT NULL UNIQUE, version INTEGER NOT NULL, created_at INTEGER NOT NULL)`,
		`CREATE TABLE mbx_post_versions (post_id TEXT NOT NULL, version INTEGER NOT NULL, author TEXT NOT NULL, title TEXT NOT NULL, body TEXT, at INTEGER NOT NULL, PRIMARY KEY (post_id, version))`,
		`INSERT INTO mbx_posts (post_id, title_key, version, created_at) VALUES ('brd_1', 'old', 1, 1)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(oldWrite, "brd_1", 1); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	for range 2 { // the second time there is nothing to do
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		p, err := st.GetPost(ctx, "brd_1", 0)
		if err != nil || p.Author != "muse" || p.Client != "" || p.Body != "b" {
			t.Fatalf("%+v %v", p, err)
		}
		_ = st.Close()
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	lim := PostLimits{PerHour: 9, PerDay: 9, Posts: 9, Bodies: 9}
	if p, _, err := st.WritePost(ctx, PostDraft{PostID: "brd_1", Version: 1, Author: "x（自称）", Client: "c1", Body: "c"}, now, lim); err != nil || p.Client != "c1" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := st.db.Exec(oldWrite, "brd_1", 3); err != nil {
		t.Fatal("an older gateway cannot write any more: ", err)
	}
	p, err := st.GetPost(ctx, "brd_1", 2)
	if err != nil || len(p.History) != 3 || p.History[0].Client != "" || p.History[1].Client != "c1" || p.History[2].Client != "" {
		t.Fatalf("%+v %v", p, err)
	}
}
