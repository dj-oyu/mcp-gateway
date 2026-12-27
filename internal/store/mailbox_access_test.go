package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func (f *mbxFixture) tokens(n string) MailboxTokens {
	return MailboxTokens{Access: "a" + n, Refresh: "r" + n, AccessExpires: f.now.Add(time.Hour), RefreshExpires: f.now.Add(720 * time.Hour)}
}

func TestMailboxConnection(t *testing.T) {
	f := newMbx(t)
	conn := MailboxConnection{ID: "c1", Agent: "dots", ClientID: "app", ClientName: "ChatGPT", CreatedAt: f.now}
	if err := f.st.CreateMailboxConnection(f.ctx, conn, f.tokens("1")); err != nil {
		t.Fatal(err)
	}
	find := func(hash string) error {
		c, err := f.st.FindMailboxConnection(f.ctx, hash, f.now)
		if err == nil && c != conn {
			t.Fatalf("%+v", c)
		}
		return err
	}
	if err := find("a1"); err != nil {
		t.Fatal(err)
	}
	if err := find("r1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refresh token opened the mailbox: %v", err)
	}
	// The lookup of /mcp must know nothing of it, whatever version runs.
	if _, err := f.st.ValidateAccessToken(f.ctx, "a1", f.now); err == nil {
		t.Fatal("/mcp accepts a mailbox token")
	}
	if err := f.st.RotateMailboxConnection(f.ctx, "r1", "other", f.now, f.tokens("x")); !errors.Is(err, ErrClientMatch) {
		t.Fatal(err)
	}
	if err := f.st.RotateMailboxConnection(f.ctx, "a1", "app", f.now, f.tokens("x")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := f.st.RotateMailboxConnection(f.ctx, "r1", "app", f.now, f.tokens("2")); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(find("a1"), find("a2")); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RotateMailboxConnection(f.ctx, "r1", "app", f.now, f.tokens("3")); !errors.Is(err, ErrTokenReuse) {
		t.Fatal(err)
	}
	if err := find("a2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a copied refresh token must end the connection: %v", err)
	}

	// Asking again replaces the connection, and time ends it.
	for i, id := range []string{"c2", "c3"} {
		conn.ID = id
		if err := f.st.CreateMailboxConnection(f.ctx, conn, f.tokens(id)); err != nil {
			t.Fatal(i, err)
		}
	}
	if l, err := f.st.ListMailboxConnections(f.ctx, f.now); err != nil || len(l) != 1 || l[0].ID != "c3" {
		t.Fatalf("%+v %v", l, err)
	}
	f.now = f.now.Add(time.Hour)
	if err := find("ac3"); !errors.Is(err, ErrNotFound) {
		t.Fatal("an expired token still works")
	}
	f.now = f.now.Add(720 * time.Hour)
	if l, _ := f.st.ListMailboxConnections(f.ctx, f.now); len(l) != 0 {
		t.Fatalf("%+v", l)
	}
	if n, err := f.st.SweepMailbox(f.ctx, f.now, time.Hour); err != nil || n == 0 || f.count("mbx_connections")+f.count("mbx_connection_tokens") != 0 {
		t.Fatal(n, err)
	}
	before := f.changes()
	if _, err := f.st.SweepMailbox(f.ctx, f.now, time.Hour); err != nil || f.changes() != before {
		t.Fatal("an idle sweep wrote something", err)
	}
}

func TestMailboxCallbackHostsNeedTheHuman(t *testing.T) {
	f := newMbx(t)
	for i := range maxAskedHosts + 2 {
		host := string(rune('a'+i)) + ".example.com"
		if allowed, asked, err := f.st.AskMailboxCallbackHost(f.ctx, "dots", host, f.now); err != nil || allowed || asked != (i < maxAskedHosts) {
			t.Fatal(i, allowed, asked, err)
		}
	}
	if err := f.st.SetMailboxCallbackHost(f.ctx, "dots", "a.example.com", true); err != nil {
		t.Fatal(err)
	}
	if allowed, asked, err := f.st.AskMailboxCallbackHost(f.ctx, "dots", "a.example.com", f.now); err != nil || !allowed || asked {
		t.Fatal(allowed, asked, err)
	}
	if ok, _ := f.st.MailboxCallbackAllowed(f.ctx, "muse", "a.example.com"); ok {
		t.Fatal("a host allowed for one agent counts for another")
	}
	if err := f.st.SetMailboxCallbackHost(f.ctx, "dots", "a.example.com", false); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.st.MailboxCallbackAllowed(f.ctx, "dots", "a.example.com"); ok {
		t.Fatal("a removed host is still allowed")
	}
}

func TestMailboxUnreadEvents(t *testing.T) {
	f := newMbx(t)
	next := func(agent, name string, after int64) (string, int64) {
		ev, err := f.st.NextUnreadMailboxEvent(f.ctx, agent, name, after, f.now)
		if errors.Is(err, ErrNotFound) {
			return "", 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return ev.LetterID, ev.Cursor
	}
	a := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	b := f.send(f.draft("claude", "muse", "request", "b")).LetterID
	if id, c := next("muse", "letter.received", 0); id != a || c != 1 {
		t.Fatal(id, c)
	}
	if ev, err := f.st.LastUnreadMailboxEvent(f.ctx, "muse", 0, f.now); err != nil || ev.LetterID != b {
		t.Fatal(ev, err)
	}
	f.take("muse")
	if id, _ := next("muse", "letter.received", 0); id != b {
		t.Fatal("a letter that was taken needs no wake")
	}
	f.now = f.now.Add(15 * time.Minute)
	if _, err := f.st.SettleMailbox(f.ctx, f.now, 2); err != nil {
		t.Fatal(err)
	}
	if id, c := next("muse", "letter.received", 2); id != a || c != 3 {
		t.Fatal("a letter that came back is new again:", id, c)
	}
	f.take("muse") // a, the oldest
	if _, _, err := f.ask("muse", a, "?"); err != nil {
		t.Fatal(err)
	}
	if id, _ := next("claude", "letter.replied", 0); id != a {
		t.Fatal("a question is news")
	}
	f.take("claude")
	if id, _ := next("claude", "letter.replied", 0); id != "" {
		t.Fatal("a question that was read is not")
	}
	if err := f.reply("muse", a, "x"); err != nil {
		t.Fatal(err)
	}
	if id, c := next("claude", "letter.replied", 0); id != a || c != 2 {
		t.Fatal(id, c)
	}
	evs, upTo, more, err := f.st.ListMailboxEvents(f.ctx, "muse", "letter.received", 0, 2)
	if err != nil || len(evs) != 2 || upTo != 2 || !more {
		t.Fatal(evs, upTo, more, err)
	}
	if evs, upTo, more, _ = f.st.ListMailboxEvents(f.ctx, "muse", "letter.received", upTo, 2); len(evs) != 1 || upTo != 3 || more {
		t.Fatal(evs, upTo, more)
	}
	if c, err := f.st.LastMailboxEventBefore(f.ctx, "muse", f.now); err != nil || c != 2 {
		t.Fatal(c, err)
	}
}

func TestDatabaseIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix file modes")
	}
	path := filepath.Join(t.TempDir(), "gateway.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatal(p, fi, err)
		}
	}
}
