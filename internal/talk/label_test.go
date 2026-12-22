package talk

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (w *world) labels() string {
	w.t.Helper()
	out := []string{}
	for _, n := range w.must(200, "GET", "/api/me", nil)["nodes"].([]any) {
		m := n.(map[string]any)
		out = append(out, text(m["name"])+"="+text(m["label"]))
	}
	return strings.Join(out, " ")
}

func TestAMachineCanBeCalledSomethingElse(t *testing.T) {
	w := newWorld(t)
	w.first()
	w.join("pyramid")
	w.join("win")
	name := func(want int, node, label string) {
		t.Helper()
		w.must(want, "POST", "/api/nodes/"+node+"/label", map[string]string{"label": label})
	}
	is := func(want string) {
		t.Helper()
		if got := w.labels(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	is("pyramid= win=")
	name(200, "pyramid", " 居間の　<b>AI</b> ")
	is("pyramid=居間の <b>AI</b> win=")
	// Two machines that look alike would let a reply go to the wrong one.
	name(400, "win", "居間の <B>ai</B>")
	name(400, "win", "Pyramid")
	name(400, "win", strings.Repeat("長", 25))
	name(400, "win", "a\u202eb")
	name(404, "nobody", "x")
	name(200, "win", strings.Repeat("長", 24))
	name(200, "win", "win")
	is("pyramid=居間の <b>AI</b> win=")
	w.join("pyramid") // the same machine, set up again
	is("pyramid=居間の <b>AI</b> win=")
	name(200, "pyramid", "")
	is("pyramid= win=")
	name(200, "pyramid", "居間")
	w.must(200, "POST", "/api/nodes/pyramid/remove", nil)
	w.join("pyramid")
	is("pyramid= win=")
	w.later(verifyWindow + time.Second)
	name(428, "pyramid", "x")
	w.token = "made-up"
	name(401, "pyramid", "x")
}

func TestAStoreFromBeforeLabelsIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "talk.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE nodes (name TEXT PRIMARY KEY, key_hash BLOB NOT NULL UNIQUE, joined_at INTEGER NOT NULL, seen_at INTEGER NOT NULL);
		INSERT INTO nodes VALUES ('pyramid', x'00', 1, 2)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	for range 2 {
		s, err := openStore(path, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := s.nodes(); err != nil || len(n) != 1 || n[0].Name != "pyramid" || n[0].SeenAt != 2 {
			t.Error(n, err)
		}
		_ = s.db.Close()
	}
}
