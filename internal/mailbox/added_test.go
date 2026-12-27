package mailbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

func TestAgentsAreAddedAndRemovedWithoutTheConfiguration(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.box.SetPeers(ctx, []Peer{{Name: "muse"}}); err != nil {
		t.Fatal(err)
	}
	f.must(f.box.AddAgent(ctx, " antigravity ", "Google Antigravity"))
	f.sees("muse", "claude", "antigravity")
	if !f.box.Added("antigravity") || f.box.Added("muse") || f.box.Added("claude") {
		t.Fatal("who was added on a page")
	}
	f.refused("muse", "send", `{"to":"antigravity","subject":"s","body":"b"}`, "鍵も接続もない")
	if _, err := f.box.IssueKey(ctx, "antigravity"); err != nil {
		t.Fatal(err)
	}
	sent := f.call("muse", "send", `{"to":"antigravity","subject":"s","body":"b"}`)

	for name, title := range map[string]string{"antigravity": "", "muse": "", "claude": "", "human": "", "Gemini": "", "-x": "", "": "", "x": "a\nb", "y": strings.Repeat("あ", 61), "z": "a\u202eb"} {
		if err, why := f.box.AddAgent(ctx, name, title), StartError(""); !errors.As(err, &why) {
			t.Errorf("%q %q = %v", name, title, err)
		}
	}
	f.must(f.box.SetTitle(ctx, "antigravity", "反重力"))
	for _, name := range []string{"muse", "claude", "nobody"} {
		if err := f.box.SetTitle(ctx, name, "x"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(name, err)
		}
		if err := f.box.RemoveAgent(ctx, name); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(name, err)
		}
	}

	// It is there after a restart, and the start URL comes and goes without it.
	f.must(f.box.SetStart(ctx, "antigravity", "https://example.com/hook", "token"))
	again := New(Config{Store: f.st, Peers: []Peer{{Name: "muse"}}})
	f.must(again.LoadStarts(ctx))
	if p := again.Peers(); len(p) != 2 || p[1].Title != "反重力" || p[1].WakeKey != "token" {
		t.Fatal(p)
	}
	f.must(f.box.RemoveStart(ctx, "antigravity"))
	if p := f.box.Peers()[1]; p.Title != "反重力" || p.WakeURL != "" || p.Delivery != DeliveryEvents {
		t.Fatal(p)
	}

	// The configuration wins over an entry of the same name.
	f.must(f.box.SetPeers(ctx, []Peer{{Name: "antigravity", Title: "fixed"}}))
	if p := f.box.Peers(); len(p) != 1 || p[0].Title != "fixed" || f.box.Added("antigravity") {
		t.Fatal(p)
	}
	f.must(f.box.SetPeers(ctx, []Peer{{Name: "muse"}}))

	f.must(f.box.RemoveAgent(ctx, "antigravity"))
	f.sees("muse", "claude")
	if keys, _ := f.box.Keys(ctx); len(keys) != 2 { // of muse and pi
		t.Fatal(keys)
	}
	if l, err := f.box.Letter(ctx, sent.ID); err != nil || l.Body != "b" {
		t.Fatal("the letter went with the agent", err)
	}
	// A later agent of that name has none of the access.
	f.must(f.box.AddAgent(ctx, "antigravity", ""))
	if keys, _ := f.box.Keys(ctx); len(keys) != 2 { // of muse and pi
		t.Fatal(keys)
	}
}

func TestARemovedAgentLosesItsCallbackHosts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.must(f.box.AddAgent(ctx, "antigravity", ""))
	const host = "hooks.example.com"
	if _, _, err := f.st.AskMailboxCallbackHost(ctx, "antigravity", host, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.must(f.box.SetCallbackHost(ctx, "antigravity", host, true))
	f.must(f.box.RemoveAgent(ctx, "antigravity"))
	f.must(f.box.AddAgent(ctx, "antigravity", ""))
	if hosts, err := f.box.CallbackHosts(ctx); err != nil || len(hosts) != 0 {
		t.Fatal("the permission came back:", hosts, err)
	}
}

func TestSuggestAgent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.must(f.box.SetPeers(ctx, []Peer{{Name: "muse"}, {Name: "gemini"}}))
	for client, want := range map[string]string{
		"Google Antigravity": "google-antigravity", "Gemini": "gemini-2", "  Muse!  (web) ": "muse-web", "3D  Tool": "d-tool", "Claude": "",
		"日本語": "", "": "", "123": "", "Admin": "",
		strings.Repeat("very long ", 9): "very-long-very-long-very-long-ve",
	} {
		name, title := f.box.SuggestAgent(client)
		if name != want {
			t.Errorf("%q = %q", client, name)
		}
		if name != "" && f.box.AddAgent(ctx, name, title) != nil {
			t.Errorf("%q: the suggestion %q %q is refused", client, name, title)
		}
	}
	if _, title := f.box.SuggestAgent("a\u202e\nb" + strings.Repeat("あ", 80)); title != "ab"+strings.Repeat("あ", 58) {
		t.Errorf("%q", title)
	}
}
