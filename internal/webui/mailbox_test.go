package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

func newMailboxUI(t *testing.T) (*attUI, *mailbox.Service) {
	t.Helper()
	f := newAttUI(t)
	box := mailbox.New(mailbox.Config{
		Store: f.st, Peers: []mailbox.Peer{{Name: "muse"}}, ClientName: "claude", TTL: time.Hour, Clock: func() time.Time { return f.now },
		Limits: store.MailboxLimits{Lease: time.Minute, MaxReturns: mailbox.MaxReturns, PerConversation: 6, PerHour: 200, PerDay: 200, OpenPerPair: 200},
	})
	f.ui.box = box
	f.ui.registerMailboxRoutes(f.mux)
	return f, box
}

// write leaves a letter and returns its id.
func write(t *testing.T, box *mailbox.Service, from, tool string, args map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(args)
	out, err := box.Call(context.Background(), from, tool, raw)
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`ltr_[0-9a-f]{16}`).FindString(out)
}

func TestMailboxUI_EveryRouteNeedsTheOwner(t *testing.T) {
	f, box := newMailboxUI(t)
	id := write(t, box, "muse", "send", map[string]any{"subject": "PRIVATE", "body": "PRIVATE"})
	post := boardID(t, box, "muse", map[string]any{"title": "PRIVATE", "body": "PRIVATE"})
	if err := box.Announce(context.Background(), "PRIVATE"); err != nil {
		t.Fatal(err)
	}
	if err := box.CorrectPost(context.Background(), post, 1, "PRIVATE"); err != nil {
		t.Fatal(err)
	}
	pinned, _ := box.Announcements(context.Background())
	for _, path := range []string{"/ui/mailbox", "/ui/mailbox/agents", "/ui/mailbox/letters/" + id, "/ui/mailbox/board", "/ui/mailbox/board/" + post} {
		rec := f.do("GET", path, nil, false)
		if rec.Code != http.StatusFound || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Fatalf("%s = %d", path, rec.Code)
		}
	}
	if _, err := box.IssueKey(context.Background(), "muse"); err != nil {
		t.Fatal(err)
	}
	keys, _ := box.Keys(context.Background())
	for _, path := range []string{"/ui/mailbox/keys", "/ui/mailbox/keys/" + keys[0].KeyID + "/revoke", "/ui/mailbox/stop", "/ui/mailbox/resume", "/ui/mailbox/hosts/allow", "/ui/mailbox/hosts/remove", "/ui/mailbox/starts", "/ui/mailbox/starts/remove", "/ui/mailbox/letters/" + id + "/cancel",
		"/ui/mailbox/board/" + post + "/delete", "/ui/mailbox/board/" + post + "/correction", "/ui/mailbox/board/" + post + "/correction/delete", "/ui/mailbox/announcements", "/ui/mailbox/announcements/" + pinned[0].ID + "/delete"} {
		form := url.Values{"csrf_token": {testCSRF}, "agent": {"muse"}, "body": {"x"}, "version": {"1"}}
		if rec := f.do("POST", path, form, false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without session = %d", path, rec.Code)
		}
		form.Set("csrf_token", "wrong")
		if rec := f.do("POST", path, form, true); rec.Code != http.StatusForbidden {
			t.Fatalf("%s with a wrong csrf token = %d", path, rec.Code)
		}
	}
	after, _ := box.Keys(context.Background())
	stopped, _ := box.StoppedAt(context.Background())
	if l, _ := box.Letter(context.Background(), id); l.State != "waiting" || len(after) != 1 || !stopped.IsZero() {
		t.Fatal("a refused request changed something")
	}
	still, _ := box.Announcements(context.Background())
	if p, err := box.Post(context.Background(), post, 0); err != nil || p.Correction == nil || p.Correction.Body != "PRIVATE" || len(still) != 1 {
		t.Fatal("a refused request changed the board")
	}
}

func TestDashboard_LinksToTheMailboxOnlyWhenItRuns(t *testing.T) {
	const bell, mail = `href="/ui/attention">ベル</a>`, `href="/ui/mailbox">受信箱</a>`
	with, _ := newMailboxUI(t)
	inOrder(t, with.get("/ui/"), bell, mail)
	with.get("/ui/mailbox") // the link leads somewhere

	without := newAttUI(t).get("/ui/")
	if !strings.Contains(without, bell) || strings.Contains(without, "/ui/mailbox") {
		t.Fatalf("without a mailbox the first screen shows only the bell:\n%s", without)
	}
}

func TestMailboxUI_KeyIsShownOnce(t *testing.T) {
	f, box := newMailboxUI(t)
	keyRe := regexp.MustCompile(`mga_[0-9a-f]{64}`)
	if !strings.Contains(f.get("/ui/mailbox/agents"), "まだつながっていません") {
		t.Fatal("an agent without a key must be shown as such")
	}
	rec := f.post("/ui/mailbox/keys", url.Values{"agent": {"muse"}})
	key := keyRe.FindString(rec.Body.String())
	if rec.Code != http.StatusOK || key == "" || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "https://gw.example.test/agents/mcp") {
		t.Fatalf("issue = %d\n%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `data-src="/ui/mailbox/agents"`) {
		t.Fatal("the answer to a form must say where its live parts come from")
	}
	page := f.get("/ui/mailbox/agents")
	if keyRe.MatchString(page) || strings.Contains(page, hashToken(key)) {
		t.Fatal("the key must be shown once")
	}
	for agent, want := range map[string]int{"muse": http.StatusConflict, "stranger": http.StatusBadRequest, "claude": http.StatusBadRequest} {
		if rec := f.post("/ui/mailbox/keys", url.Values{"agent": {agent}}); rec.Code != want || keyRe.MatchString(rec.Body.String()) {
			t.Fatalf("%s = %d, want %d", agent, rec.Code, want)
		}
	}
	revoke := regexp.MustCompile(`action="(/ui/mailbox/keys/[^"]+/revoke)"`).FindStringSubmatch(page)
	if revoke == nil {
		t.Fatal("no button to stop the key")
	}
	if rec := f.post(revoke[1], nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if keys, _ := box.Keys(context.Background()); len(keys) != 0 {
		t.Fatal("the key still works")
	}
	if rec := f.post(revoke[1], nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second revoke = %d", rec.Code)
	}
}

func TestMailboxUI_Letters(t *testing.T) {
	f, box := newMailboxUI(t)
	const evil = `"><script>alert(1)</script><img src=x onerror=alert(2)>`
	if _, err := box.IssueKey(context.Background(), "muse"); err != nil {
		t.Fatal(err)
	}
	id := write(t, box, "claude", "send", map[string]any{"to": "muse", "subject": evil, "body": evil})
	letter := "/ui/mailbox/letters/" + id
	inOrder(t, f.get("/ui/mailbox"), `href="`+letter+`"`, "claude → muse", "muse の受け取り待ち", "<b>claude</b>", "依頼")
	if !strings.Contains(f.get(letter), `action="`+letter+`/cancel"`) {
		t.Fatal("an open letter can be cancelled")
	}
	write(t, box, "muse", "wait", nil)
	write(t, box, "muse", "reply", map[string]any{"id": id, "body": evil, "outcome": "needs_human"})
	inOrder(t, f.get(letter), "<b>claude</b>", "依頼", "<b>muse</b>", "質問", "claude の答え待ち", "/cancel")
	write(t, box, "claude", "reply", map[string]any{"id": id, "body": evil})
	write(t, box, "muse", "wait", nil)
	write(t, box, "muse", "reply", map[string]any{"id": id, "body": evil, "outcome": "failed"})
	inOrder(t, f.get(letter), "<b>claude</b>", "依頼", "<b>muse</b>", "質問", "<b>claude</b>", "質問への答え", "<b>muse</b>", "試したが失敗した", "まだ読んでいません")
	for _, path := range []string{"/ui/mailbox", letter} {
		body := f.get(path)
		if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img") || !strings.Contains(body, "alert(1)") || strings.Contains(body, " style=") {
			t.Fatalf("%s:\n%s", path, body)
		}
	}
	if strings.Contains(f.get(letter), "/cancel") {
		t.Fatal("a closed letter has nothing to cancel")
	}
	if rec := f.post(letter+"/cancel", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("cancel of a closed letter = %d", rec.Code)
	}
	if rec := f.do("GET", "/ui/mailbox/letters/nope", nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown letter = %d", rec.Code)
	}

	id = write(t, box, "claude", "send", map[string]any{"to": "muse", "subject": "s", "body": "b"})
	if rec := f.post("/ui/mailbox/letters/"+id+"/cancel", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/mailbox/letters/"+id {
		t.Fatalf("cancel = %d", rec.Code)
	}
	if !strings.Contains(f.get("/ui/mailbox"), "取り消し") {
		t.Fatal("the list must show the cancelled letter")
	}
}

func TestMailboxUI_StopBlocksBothSides(t *testing.T) {
	f, box := newMailboxUI(t)
	if rec := f.post("/ui/mailbox/stop", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("stop = %d", rec.Code)
	}
	if !strings.Contains(f.get("/ui/mailbox"), "止めています") {
		t.Fatal("the page must say that it is stopped")
	}
	for agent, args := range map[string]string{"claude": `{"to":"muse","subject":"s","body":"b"}`, "muse": `{"subject":"s","body":"b"}`} {
		if _, err := box.Call(context.Background(), agent, "send", json.RawMessage(args)); err == nil {
			t.Fatalf("%s can still send", agent)
		}
	}
	if rec := f.post("/ui/mailbox/resume", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("resume = %d", rec.Code)
	}
	write(t, box, "muse", "send", map[string]any{"subject": "s", "body": "b"})
}

func TestMailboxUI_HostsAndWakes(t *testing.T) {
	f, box := newMailboxUI(t)
	ctx := context.Background()
	if strings.Contains(f.get("/ui/mailbox"), "確認する") || strings.Contains(f.get("/ui/mailbox/agents"), "許可する") {
		t.Fatal("nothing to show yet")
	}
	if _, _, err := f.st.AskMailboxCallbackHost(ctx, "muse", "hooks.example.com", f.now); err != nil {
		t.Fatal(err)
	}
	host := url.Values{"agent": {"muse"}, "host": {"hooks.example.com"}}
	inOrder(t, f.get("/ui/mailbox"), "送り先を許可するか", `href="/ui/mailbox/agents"`)
	inOrder(t, f.get("/ui/mailbox/agents"), "<b>muse</b>", "hooks.example.com", "許可を求めています", "許可する", "断る")
	if rec := f.post("/ui/mailbox/hosts/allow", host); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	if strings.Contains(f.get("/ui/mailbox"), "確認する") {
		t.Fatal("an answered request still asks")
	}
	inOrder(t, f.get("/ui/mailbox/agents"), "hooks.example.com", "購読はまだありません")
	if err := f.st.PutMailboxSubscription(ctx, store.MailboxSubscription{
		ID: "sub_1", Principal: "key:1", Agent: "muse", Name: "letter.received", URL: "https://hooks.example.com/x?token=PRIVATE", Secret: "whsec_PRIVATE",
		CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), FailedAt: f.now, LastError: "timeout",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddMailboxWake(ctx, store.MailboxWake{Agent: "muse", Via: "events", Cursor: 1, LetterID: "ltr_1", At: f.now, Outcome: "http_5xx"}); err != nil {
		t.Fatal(err)
	}
	page := f.get("/ui/mailbox/agents")
	inOrder(t, page, "hooks.example.com", "新しい手紙", "時間切れ", "への知らせを止める", "最近送った知らせ", "MCP Events", "相手側の誤り")
	if strings.Contains(page, "PRIVATE") {
		t.Fatal("the address or the secret is on the screen")
	}
	if rec := f.post("/ui/mailbox/hosts/remove", host); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	if hosts, _ := box.CallbackHosts(ctx); len(hosts) != 0 {
		t.Fatal("still allowed")
	}
	if rec := f.post("/ui/mailbox/hosts/allow", host); rec.Code != http.StatusNotFound {
		t.Fatalf("a host nobody asked for = %d", rec.Code)
	}
}

func TestMailboxUI_StartURL(t *testing.T) {
	f, box := newMailboxUI(t)
	ctx := context.Background()
	form := func(agent, address, token string) url.Values {
		return url.Values{"agent": {agent}, "url": {address}, "token": {token}}
	}
	delivery := func(agent string) (p mailbox.Peer) {
		for _, p = range box.Peers() {
			if p.Name == agent {
				return p
			}
		}
		return mailbox.Peer{}
	}
	inOrder(t, f.get("/ui/mailbox/agents"), "Webhook で起こす相手を登録", `value="grok-bot"`, `type="password"`, "登録する")

	const address, token = "https://hooks.example.com/start/PRIVATE", "PRIVATE-token"
	for name, bad := range map[string]url.Values{
		"claude": form("claude", address, token), "name": form("Grok Bot", address, token), "http": form("grok-bot", "http://hooks.example.com/PRIVATE", token),
		"no token": form("grok-bot", address, " "), "two lines": form("grok-bot", address, "PRIVATE\nx"),
	} {
		rec := f.post("/ui/mailbox/starts", bad)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "もう一度入れてください") || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Fatalf("%s = %d\n%s", name, rec.Code, rec.Body)
		}
	}
	if len(box.Peers()) != 1 {
		t.Fatal("a refused entry added an agent")
	}

	if rec := f.post("/ui/mailbox/starts", form("grok-bot", address, "Bearer "+token)); rec.Code != http.StatusSeeOther {
		t.Fatalf("register = %d\n%s", rec.Code, rec.Body)
	}
	if p := delivery("grok-bot"); p.Delivery != mailbox.DeliveryPost || p.WakeURL != address || p.WakeKey != token || p.WakePerDay == 0 {
		t.Fatal("the agent is not registered as entered")
	}
	page := f.get("/ui/mailbox/agents")
	inOrder(t, page, "<h2>grok-bot</h2>", "Webhook", "hooks.example.com", "相手ごと削除")
	if strings.Contains(page, "PRIVATE") {
		t.Fatal("the URL or the token is on the screen")
	}
	if _, err := box.IssueKey(ctx, "grok-bot"); err != nil {
		t.Fatal(err)
	}
	write(t, box, "claude", "send", map[string]any{"to": "grok-bot", "subject": "s", "body": "b"})

	// Replaced, and still there after a restart.
	if rec := f.post("/ui/mailbox/starts", form("grok-bot", address+"/2", "second")); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	again := mailbox.New(mailbox.Config{Store: f.st, Peers: []mailbox.Peer{{Name: "muse"}}})
	if err := again.LoadStarts(ctx); err != nil || len(again.Peers()) != 2 || again.Peers()[1].WakeKey != "second" || delivery("grok-bot").WakeURL != address+"/2" {
		t.Fatalf("after the change: %v", err)
	}

	// Removing it ends the agent and its access. An agent of the configuration only loses the URL.
	if _, err := box.IssueKey(ctx, "muse"); err != nil {
		t.Fatal(err)
	}
	f.post("/ui/mailbox/starts", form("muse", address, token))
	for _, agent := range []string{"grok-bot", "muse"} {
		if rec := f.post("/ui/mailbox/starts/remove", url.Values{"agent": {agent}}); rec.Code != http.StatusSeeOther {
			t.Fatal(rec.Code)
		}
	}
	keys, _ := box.Keys(ctx)
	if len(box.Peers()) != 1 || delivery("muse").WakeKey != "" || len(keys) != 1 || keys[0].Agent != "muse" {
		t.Fatalf("after the removal: %d agents, %d keys", len(box.Peers()), len(keys))
	}
	if rec := f.post("/ui/mailbox/starts/remove", url.Values{"agent": {"grok-bot"}}); rec.Code != http.StatusNotFound {
		t.Fatal(rec.Code)
	}
}

// Letters of one conversation are one row and one page. The newest conversation is open at first.
func TestMailboxUI_Conversations(t *testing.T) {
	f, box := newMailboxUI(t)
	if !strings.Contains(f.get("/ui/mailbox"), "まだ手紙はありません") {
		t.Fatal("an empty mailbox must say so")
	}
	if _, err := box.IssueKey(context.Background(), "muse"); err != nil {
		t.Fatal(err)
	}
	first := write(t, box, "claude", "send", map[string]any{"to": "muse", "subject": "first", "body": "ONE"})
	l, err := box.Letter(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	other := write(t, box, "muse", "send", map[string]any{"subject": "other", "body": "OTHER"})
	f.now = f.now.Add(time.Minute)
	second := write(t, box, "claude", "send", map[string]any{"to": "muse", "subject": "second", "body": "TWO", "conversation": l.ConversationID})

	page := f.get("/ui/mailbox")
	if n := strings.Count(page, `data-at="`); n != 3 { // two rows and the open conversation
		t.Fatalf("%d", n)
	}
	inOrder(t, page, `aria-current="true"`, `<div class="subject">other</div>`, `id="reading"`, "ONE", "TWO")
	if strings.Contains(page, `class="bubble">OTHER`) {
		t.Fatal("the other conversation is open too")
	}
	for _, id := range []string{first, second} {
		inOrder(t, f.get("/ui/mailbox/letters/"+id), "panes chosen", `class="bubble">ONE`, `class="bubble">TWO`)
	}
	inOrder(t, f.get("/ui/mailbox/letters/"+other), "panes chosen", `class="bubble">OTHER`)
}

// The human sees what agents write to each other without Claude.
func TestMailboxUI_ShowsLettersBetweenTheOthers(t *testing.T) {
	f, box := newMailboxUI(t)
	ctx := context.Background()
	if err := box.SetStart(ctx, "grok-bot", "https://hooks.example.com/x", "token"); err != nil {
		t.Fatal(err)
	}
	if _, err := box.IssueKey(ctx, "grok-bot"); err != nil {
		t.Fatal(err)
	}
	id := write(t, box, "muse", "send", map[string]any{"to": "grok-bot", "subject": "peers", "body": "HELLO"})
	write(t, box, "grok-bot", "wait", nil)
	write(t, box, "grok-bot", "reply", map[string]any{"id": id, "body": "WORLD"})
	inOrder(t, f.get("/ui/mailbox"), "muse → grok-bot", "peers", "grok-bot: WORLD", "muse と grok-bot のやり取り", "HELLO", "WORLD")
	inOrder(t, f.get("/ui/mailbox/agents"), "ここにいる全員が、お互いを見つけて", "<h2>claude", "<h2>muse", "<h2>grok-bot")
}
