package mailbox

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

type fixture struct {
	t   *testing.T
	st  *store.Store
	box *Service
	now atomic.Int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{t: t, st: st}
	f.now.Store(1_800_000_000)
	f.box = New(Config{
		Store: st, Peers: []Peer{{Name: "muse", Title: "Muse"}, {Name: "pi"}}, ClientName: "Claude", TTL: 24 * time.Hour,
		Limits: store.MailboxLimits{Lease: 15 * time.Minute, MaxReturns: MaxReturns, PerConversation: 6, PerHour: 30, PerDay: 100, OpenPerPair: 5},
		Clock:  func() time.Time { return time.Unix(f.now.Load(), 0) },
	})
	for _, p := range []string{"muse", "pi"} {
		if _, err := f.box.IssueKey(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) later(d time.Duration) { f.now.Add(int64(d / time.Second)) }

type answer struct {
	ID           string
	Conversation string
	Duplicate    bool
	State        string
	Notice       string
	Status       string
	New          int
	From         map[string]int
	Stopped      bool
	Cursor       string
	Since        *int `json:"events_since_cursor"`
	Letter       *letterView
	Agents       []agentView
	Letters      json.RawMessage // a list, or a number for count_only
	raw          string
}

func (f *fixture) try(agent, tool, args string) (answer, error) {
	f.t.Helper()
	out, err := f.box.Call(context.Background(), agent, tool, json.RawMessage(args))
	a := answer{raw: out}
	if err == nil {
		if e := json.Unmarshal([]byte(out), &a); e != nil {
			f.t.Fatalf("%s: %v", out, e)
		}
	}
	return a, err
}

func (f *fixture) call(agent, tool, args string) answer {
	f.t.Helper()
	a, err := f.try(agent, tool, args)
	if err != nil {
		f.t.Fatalf("%s %s %s: %v", agent, tool, args, err)
	}
	return a
}

func (f *fixture) refused(agent, tool, args, want string) {
	f.t.Helper()
	if a, err := f.try(agent, tool, args); err == nil || !strings.Contains(err.Error(), want) {
		f.t.Fatalf("%s %s %s: %q err=%v, want an error with %q", agent, tool, args, a.raw, err, want)
	}
}

// phone returns the entries that ring the phone or are on the human's list.
func (f *fixture) phone() []store.AttentionItem {
	f.t.Helper()
	items, err := f.st.ListOpenAttentionItems(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return items
}

func TestRequestAndReply(t *testing.T) {
	f := newFixture(t)
	sent := f.call("claude", "send", `{"to":"muse","subject":"日付","body":"今日の日付を返して"}`)
	if a := f.call("claude", "wait", `{"id":"`+sent.ID+`"}`); a.Letter.State != "waiting" || a.Status == "" {
		t.Fatalf("before the other side looked: %s", a.raw)
	}
	got := f.call("muse", "wait", `{}`)
	if got.Letter == nil || got.Letter.ID != sent.ID || got.Letter.Body != "今日の日付を返して" || got.Notice != contentNotice {
		t.Fatalf("muse got %s", got.raw)
	}
	if a := f.call("muse", "wait", `{}`); a.Letter != nil {
		t.Fatalf("a taken letter came again: %s", a.raw)
	}
	if len(f.phone()) != 0 {
		t.Fatal("a letter to Muse must not ring the phone")
	}
	f.call("muse", "reply", `{"id":"`+sent.ID+`","body":"2026-12-26"}`)
	if !f.call("muse", "reply", `{"id":"`+sent.ID+`","body":"2026-12-26"}`).Duplicate {
		t.Fatal("a repeated reply must be recognised")
	}
	f.refused("muse", "reply", `{"id":"`+sent.ID+`","body":"別の返事"}`, "返事済み")
	a := f.call("claude", "wait", `{"id":"`+sent.ID+`"}`)
	if a.Letter.Reply == nil || a.Letter.Reply.Body != "2026-12-26" || a.Letter.Reply.From != "muse" || a.Notice == "" {
		t.Fatalf("reply = %s", a.raw)
	}
	if a := f.call("claude", "wait", `{}`); a.Letter != nil {
		t.Fatalf("a read reply was offered again: %s", a.raw)
	}
	if len(f.phone()) != 0 {
		t.Fatal("the entry must go away once Claude has read the reply")
	}
}

func TestLetterToClaudeRingsThePhoneWithoutItsText(t *testing.T) {
	f := newFixture(t)
	f.call("muse", "send", `{"to":"claude","subject":"SECRET-SUBJECT","body":"SECRET-BODY"}`)
	f.call("muse", "send", `{"to":"claude","kind":"notice","subject":"SECRET-SUBJECT 2","body":"SECRET-BODY"}`)
	items := f.phone()
	if len(items) != 1 || items[0].Kind != "done" {
		t.Fatalf("items = %+v, want one quiet entry for the whole box", items)
	}
	raw, _ := json.Marshal(items)
	if strings.Contains(string(raw), "SECRET") || !strings.Contains(string(raw), "muse") {
		t.Fatalf("entry = %s", raw)
	}
	c := f.call("claude", "wait", `{"count_only":true}`)
	if c.New != 2 || c.From["muse"] != 2 || strings.Contains(c.raw, "SECRET") {
		t.Fatalf("count = %s", c.raw)
	}
	f.call("claude", "wait", `{}`)
	if len(f.phone()) != 1 {
		t.Fatal("one letter is still unread")
	}
	f.call("claude", "wait", `{}`)
	if len(f.phone()) != 0 {
		t.Fatal("the entry must go away after the last letter")
	}
	c = f.call("claude", "wait", `{"count_only":true,"cursor":"`+c.Cursor+`"}`)
	if c.New != 0 || c.Since == nil || *c.Since != 0 {
		t.Fatalf("count = %s", c.raw)
	}
	// The next letter is news again.
	f.call("muse", "send", `{"to":"claude","kind":"notice","subject":"x","body":"x"}`)
	if len(f.phone()) != 1 {
		t.Fatal("a later letter must ring again")
	}
}

func TestResendMakesOneLetter(t *testing.T) {
	f := newFixture(t)
	args := `{"to":"muse","subject":"s","body":"b","key":"k1"}`
	first, again := f.call("claude", "send", args), f.call("claude", "send", args)
	if first.ID != again.ID || !again.Duplicate {
		t.Fatalf("%s / %s", first.raw, again.raw)
	}
	f.refused("claude", "send", `{"to":"muse","subject":"s","body":"other","key":"k1"}`, "新しい key")
	c := f.call("muse", "wait", `{"count_only":true,"cursor":"0"}`)
	if c.New != 1 || *c.Since != 1 {
		t.Fatalf("one letter and one event, got %s", c.raw)
	}
}

func TestConversationLimitTellsTheHuman(t *testing.T) {
	f := newFixture(t)
	conv := ""
	for i, from := range []string{"claude", "muse", "claude"} {
		to := map[string]string{"claude": "muse", "muse": "claude"}[from]
		s := f.call(from, "send", `{"to":"`+to+`","subject":"s`+string(rune('0'+i))+`","body":"b","conversation":"`+conv+`"}`)
		conv = s.Conversation
		f.call(to, "wait", `{}`)
		f.call(to, "reply", `{"id":"`+s.ID+`","body":"ok"}`)
		f.call(from, "wait", `{}`)
	}
	if len(f.phone()) != 0 {
		t.Fatal("nothing to tell yet")
	}
	for range 3 {
		f.refused("muse", "send", `{"to":"claude","subject":"more","body":"b","conversation":"`+conv+`"}`, "6 通")
	}
	if items := f.phone(); len(items) != 1 || items[0].Kind != "blocked" {
		t.Fatalf("the human must be told once: %+v", items)
	}
	f.call("muse", "send", `{"to":"claude","subject":"new talk","body":"b"}`)
}

func TestAbandonedLetterTellsTheHuman(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.call("claude", "send", `{"to":"muse","subject":"s","body":"b"}`)
	f.call("muse", "wait", `{}`)
	f.later(16 * time.Minute)
	f.box.Settle(ctx)
	if a := f.call("muse", "wait", `{}`); a.Letter == nil || a.Letter.ID != s.ID || a.Letter.Returns != 1 {
		t.Fatalf("the letter must come back once: %s", a.raw)
	}
	f.later(16 * time.Minute)
	f.box.Settle(ctx)
	f.box.Settle(ctx)
	if items := f.phone(); len(items) != 1 || items[0].Kind != "failed" {
		t.Fatalf("items = %+v", items)
	}
	if a := f.call("claude", "wait", `{"id":"`+s.ID+`"}`); a.Letter.State != "expired" {
		t.Fatalf("state = %s", a.raw)
	}
	f.refused("muse", "reply", `{"id":"`+s.ID+`","body":"late"}`, "期限切れ")
}

func TestStop(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.call("claude", "send", `{"to":"muse","subject":"s","body":"b"}`)
	if err := f.box.SetStopped(ctx, true); err != nil {
		t.Fatal(err)
	}
	f.refused("claude", "send", `{"to":"muse","subject":"s2","body":"b"}`, "停止")
	f.refused("muse", "send", `{"to":"claude","subject":"s2","body":"b"}`, "停止")
	f.refused("muse", "wait", `{}`, "停止")
	f.refused("claude", "wait", `{}`, "停止")
	f.refused("muse", "reply", `{"id":"`+s.ID+`","body":"b"}`, "停止")
	if c := f.call("muse", "wait", `{"count_only":true}`); !c.Stopped {
		t.Fatalf("count = %s", c.raw)
	}
	f.call("claude", "show", `{}`)
	if err := f.box.SetStopped(ctx, false); err != nil {
		t.Fatal(err)
	}
	if a := f.call("muse", "wait", `{}`); a.Letter == nil {
		t.Fatal("the letter must have survived the stop")
	}
}

func TestStrangersAndBadInput(t *testing.T) {
	f := newFixture(t)
	s := f.call("claude", "send", `{"to":"muse","subject":"s","body":"PRIVATE"}`)
	f.refused("pi", "show", `{"id":"`+s.ID+`"}`, "ありません")
	f.refused("pi", "reply", `{"id":"`+s.ID+`","body":"b"}`, "ありません")
	f.refused("pi", "wait", `{"id":"`+s.ID+`"}`, "ありません")
	f.refused("pi", "send", `{"to":"claude","subject":"s","body":"b","conversation":"`+s.Conversation+`"}`, "会話はありません")
	if a := f.call("pi", "show", `{}`); string(a.Letters) != "[]" {
		t.Fatalf("list = %s", a.raw)
	}
	f.refused("muse", "send", `{"to":"nobody","subject":"s","body":"b"}`, "送れる相手: claude、pi")
	f.refused("muse", "send", `{"to":"muse","subject":"s","body":"b"}`, "送れません")
	f.refused("claude", "send", `{"subject":"s","body":"b"}`, "送れる相手: muse、pi") // say which
	f.refused("muse", "wait", `{"id":"`+s.ID+`"}`, "自分が送った依頼")
	f.refused("muse", "reply", `{"id":"`+s.ID+`","body":"b"}`, "先に wait")
	// Looking at the list or at an untaken letter does not hand out the work.
	if a := f.call("muse", "show", `{"id":"`+s.ID+`"}`); strings.Contains(a.raw, "PRIVATE") || a.Status == "" {
		t.Fatalf("show = %s", a.raw)
	}
	for args, want := range map[string]string{
		`{"to":"muse","subject":"","body":"b"}`:                                            "subject が空",
		`{"to":"muse","subject":"a\nb","body":"b"}`:                                        "改行なし",
		`{"to":"muse","subject":"` + strings.Repeat("あ", 121) + `","body":"b"}`:            "120 文字",
		`{"to":"muse","subject":"s","body":" "}`:                                           "body が空",
		`{"to":"muse","subject":"s","body":"a\u0000"}`:                                     "使えない文字",
		`{"to":"muse","subject":"s","body":"` + strings.Repeat("a", maxBodyBytes+1) + `"}`: "16 KiB",
		`{"to":"muse","subject":"s","body":"b","kind":"reply"}`:                            "request か notice",
		`{"to":"muse","subject":"s","body":"b","cc":"pi"}`:                                 `"cc"`,
		`{"to":"muse","subject":"s","body":"b","expires_in_min":-1}`:                       "1 以上",
		`{"to":["muse","pi"],"subject":"s","body":"b"}`:                                    "引数の形", // no broadcast
		`[]`: "引数の形",
	} {
		f.refused("claude", "send", args, want)
	}
	f.refused("claude", "exec", `{}`, "ツールはありません")
	f.refused("claude", "wait", `{"count_only":true,"cursor":"x"}`, "cursor")
	if len(f.phone()) != 0 {
		t.Fatal("refusals are no news for the human")
	}
}

func TestLimitsPerPairAndExpiry(t *testing.T) {
	f := newFixture(t)
	for i := range 5 {
		f.call("claude", "send", `{"to":"muse","subject":"s`+string(rune('0'+i))+`","body":"b","expires_in_min":"10"}`)
	}
	f.refused("claude", "send", `{"to":"muse","subject":"s6","body":"b"}`, "5 件")
	f.call("claude", "send", `{"to":"pi","subject":"s6","body":"b"}`) // another agent is not affected
	f.later(11 * time.Minute)
	f.call("claude", "send", `{"to":"muse","subject":"s6","body":"b"}`)
	if c := f.call("muse", "wait", `{"count_only":true}`); c.New != 1 {
		t.Fatalf("expired letters must not count: %s", c.raw)
	}
}

func TestLongPoll(t *testing.T) {
	f := newFixture(t)
	got := make(chan answer, 1)
	go func() { got <- f.call("muse", "wait", `{"timeout_sec":30}`) }()
	for {
		f.box.mu.Lock()
		waiting := f.box.news["muse"] != nil
		f.box.mu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	f.call("claude", "send", `{"to":"muse","subject":"s","body":"b"}`)
	select {
	case a := <-got:
		if a.Letter == nil {
			t.Fatalf("got %s", a.raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the letter must end the wait")
	}
	for range maxWaiters {
		f.box.enterWait("muse")
	}
	f.refused("muse", "wait", `{"timeout_sec":1}`, "同時に")
	for range maxWaiters {
		f.box.leaveWait("muse")
	}

	// Shutdown ends a wait at once.
	ctx, cancel := context.WithCancel(context.Background())
	go f.box.Run(ctx)
	cancel()
	start := time.Now()
	f.call("muse", "wait", `{"timeout_sec":30}`)
	if time.Since(start) > 5*time.Second {
		t.Fatal("shutdown had to wait for the long poll")
	}
}

func TestRevokedKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	keys, _ := f.box.Keys(ctx)
	for _, k := range keys {
		if err := f.box.RevokeKey(ctx, k.KeyID); err != nil {
			t.Fatal(err)
		}
	}
	f.refused("claude", "send", `{"to":"muse","subject":"s","body":"b"}`, "鍵も接続もない")
	raw, err := f.box.IssueKey(ctx, "muse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.box.IssueKey(ctx, "nobody"); err != ErrUnknownPeer {
		t.Fatalf("err = %v", err)
	}
	for header, want := range map[string]string{
		"Bearer " + raw: "muse", raw: "", "Bearer " + raw[:20]: "", "Bearer mga_" + strings.Repeat("0", 64): "", "": "", "Bearer mgd_" + raw[4:]: "",
	} {
		r := httptest.NewRequest("POST", "/agents/mcp", nil)
		r.Header.Set("Authorization", header)
		if c, ok := f.box.Authenticate(r); ok != (want != "") || ok && (c.Agent != want || !strings.HasPrefix(c.Principal, "key:")) {
			t.Errorf("%.12s… = %+v %v", header, c, ok)
		}
	}
	// An agent that was taken out of the configuration is locked out, whatever keys are left.
	f.box.peers = []Peer{{Name: "pi"}}
	r := httptest.NewRequest("POST", "/agents/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	if _, ok := f.box.Authenticate(r); ok {
		t.Fatal("a removed agent still gets in")
	}
}

func TestCommand(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for id, name := range map[string]string{"c1": "Claude", "g1": "gemini-cli"} {
		if err := f.st.CreateClient(ctx, store.Client{ClientID: id, ClientName: name, CreatedAt: time.Unix(1, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	claude := attention.WithAgent(ctx, "oauth:c1")
	for principal, want := range map[string]bool{"oauth:c1": true, "oauth:g1": false, "oauth:unknown": false, "tunnel": false, "": false} {
		c := attention.WithAgent(ctx, principal)
		if f.box.Visible(c) != want {
			t.Errorf("Visible(%q) = %v", principal, !want)
		}
		if _, err := f.box.AgentCommand(c, []string{"show"}, ""); (err == nil) != want {
			t.Errorf("AgentCommand(%q) err = %v", principal, err)
		}
	}
	run := func(stdin string, args ...string) (string, error) { return f.box.AgentCommand(claude, args, stdin) }
	if out, err := run("長い 本文\n2 行目", "send", "--to=muse", "--subject", "件名", "--stdin", "--expires-in-min", "30"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if out, err := run("", "send", "--json", `{"to":"muse","subject":"s","body":"b","expires_in_min":30}`); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if a := f.call("muse", "wait", `{}`); a.Letter.Body != "長い 本文\n2 行目" || a.Letter.Subject != "件名" {
		t.Fatalf("got %s", a.raw)
	}
	if out, err := run("", "wait", "--count-only"); err != nil || !strings.Contains(out, `"new": 0`) {
		t.Fatalf("%s %v", out, err)
	}
	for _, bad := range [][]string{{}, {"--to", "muse"}, {"send", "muse"}, {"send", "--to"}, {"send", "--json", "[]"}, {"send", "--json", "null"}, {"fly"}} {
		if out, err := run("", bad...); err == nil {
			t.Errorf("%v = %s", bad, out)
		}
	}
}
