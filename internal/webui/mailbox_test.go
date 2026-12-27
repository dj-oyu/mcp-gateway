package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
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

// data reads what a page shows, the way the script does, and makes sure that the document of the
// same address starts with the same.
func data[T any](t *testing.T, f *attUI, key string, want int) T {
	t.Helper()
	var a struct {
		App, CSRF string
		View      T
	}
	rec := f.do("GET", "/ui/mailbox/data"+key, nil, true)
	if rec.Code != want || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("data%s = %d %v %s", key, rec.Code, rec.Header(), rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil || a.CSRF != testCSRF || a.App != mailboxVersion {
		t.Fatalf("data%s: %v %s", key, err, rec.Body)
	}
	page := f.do("GET", "/ui/mailbox"+key, nil, true)
	first := regexp.MustCompile(`(?s)<script type="application/json" id="first" nonce="[^"]+">(.*?)</script>`).FindStringSubmatch(page.Body.String())
	if page.Code != want || first == nil || first[1] != rec.Body.String() || strings.Contains(first[1], "<") {
		t.Fatalf("the document of %q = %d and starts with something else:\n%s", key, page.Code, page.Body)
	}
	return a.View
}

func inboxOf(t *testing.T, f *attUI, key string) inboxView { return data[inboxView](t, f, key, 200) }
func agentsOf(t *testing.T, f *attUI) agentsView           { return data[agentsView](t, f, "/agents", 200) }

// labels are who said what in a conversation, in order.
func labels(v inboxView) (out []string) {
	for _, l := range v.Open.Letters {
		for _, s := range l.Said {
			out = append(out, s.By+" "+s.Label+" "+s.Body)
		}
	}
	return out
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
		path = strings.Replace(path, "/ui/mailbox", "/ui/mailbox/data", 1)
		if rec = f.do("GET", path, nil, false); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Fatalf("%s = %d", path, rec.Code)
		}
	}
	if _, err := box.IssueKey(context.Background(), "muse"); err != nil {
		t.Fatal(err)
	}
	keys, _ := box.Keys(context.Background())
	for _, path := range []string{"/ui/mailbox/keys", "/ui/mailbox/keys/" + keys[0].KeyID + "/revoke", "/ui/mailbox/stop", "/ui/mailbox/resume", "/ui/mailbox/hosts/allow", "/ui/mailbox/hosts/remove", "/ui/mailbox/agents/add", "/ui/mailbox/agents/title", "/ui/mailbox/agents/remove", "/ui/mailbox/starts", "/ui/mailbox/starts/remove", "/ui/mailbox/letters/" + id + "/cancel",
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
	if v := agentsOf(t, f); v.Issuer != "https://gw.example.test" || len(v.Agents) != 2 || v.Agents[1].Name != "muse" || v.Agents[1].Dot != "off" || v.Agents[1].Key != nil {
		t.Fatalf("%+v", v)
	}
	rec := f.post("/ui/mailbox/keys", url.Values{"agent": {"muse"}})
	key := keyRe.FindString(rec.Body.String())
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Body.String() != `{"agent":"muse","key":"`+key+`"}` {
		t.Fatalf("issue = %d\n%s", rec.Code, rec.Body)
	}
	if page := f.get("/ui/mailbox/agents"); keyRe.MatchString(page) || strings.Contains(page, hashToken(key)) {
		t.Fatal("the key must be shown once")
	}
	v := agentsOf(t, f)
	if v.Agents[1].Dot != "ready" || v.Agents[1].Key == nil {
		t.Fatalf("%+v", v)
	}
	for agent, want := range map[string]int{"muse": http.StatusConflict, "stranger": http.StatusBadRequest, "claude": http.StatusBadRequest} {
		if rec := f.post("/ui/mailbox/keys", url.Values{"agent": {agent}}); rec.Code != want || keyRe.MatchString(rec.Body.String()) || !strings.Contains(rec.Body.String(), `{"error":"`) {
			t.Fatalf("%s = %d %s, want %d", agent, rec.Code, rec.Body, want)
		}
	}
	revoke := "/ui/mailbox/keys/" + v.Agents[1].Key.ID + "/revoke"
	if rec := f.post(revoke, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if keys, _ := box.Keys(context.Background()); len(keys) != 0 {
		t.Fatal("the key still works")
	}
	if rec := f.post(revoke, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second revoke = %d", rec.Code)
	}
}

// The script sends the token of the session in a header.
func TestMailboxUI_TakesTheTokenFromTheHeader(t *testing.T) {
	f, box := newMailboxUI(t)
	for _, token := range []string{"wrong", testCSRF} { // in this order: the right one stops the mailbox
		want := http.StatusNoContent
		if token == "wrong" {
			want = http.StatusForbidden
		}
		req := httptest.NewRequest("POST", "/ui/mailbox/stop", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sess"})
		req.Header.Set("X-CSRF-Token", token)
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		if at, _ := box.StoppedAt(context.Background()); rec.Code != want || at.IsZero() != (want == http.StatusForbidden) {
			t.Fatalf("%s = %d", token, rec.Code)
		}
	}
}

func TestMailboxUI_Letters(t *testing.T) {
	f, box := newMailboxUI(t)
	const evil = `"></script><script>alert(1)</script><img src=x onerror=alert(2)>`
	if _, err := box.IssueKey(context.Background(), "muse"); err != nil {
		t.Fatal(err)
	}
	id := write(t, box, "claude", "send", map[string]any{"to": "muse", "subject": evil, "body": evil})
	key := "/letters/" + id
	v := inboxOf(t, f, "")
	if len(v.Threads) != 1 || v.More || v.Threads[0].Letter != id || v.Threads[0].From != "claude" || v.Threads[0].To != "muse" || v.Threads[0].Subject != evil || v.Threads[0].Status != "muse の受け取り待ち" || v.Threads[0].Snippet != evil {
		t.Fatalf("%+v", v)
	}
	if !v.Open.Letters[0].Open || v.Open.Letters[0].Hop != 1 || v.Open.ID != v.Threads[0].ID || !reflect.DeepEqual(v.Open.Between, []string{"claude", "muse"}) {
		t.Fatalf("%+v", v.Open)
	}
	write(t, box, "muse", "wait", nil)
	write(t, box, "muse", "reply", map[string]any{"id": id, "body": evil, "outcome": "needs_human"})
	v = inboxOf(t, f, key)
	if l := v.Open.Letters[0]; l.Status != "claude の答え待ち" || l.Tone != "blocked" || !l.Open || l.Said[1].Tone != "blocked" {
		t.Fatalf("%+v", l)
	}
	write(t, box, "claude", "reply", map[string]any{"id": id, "body": evil})
	write(t, box, "muse", "wait", nil)
	write(t, box, "muse", "reply", map[string]any{"id": id, "body": evil, "outcome": "failed"})
	v = inboxOf(t, f, key)
	want := []string{"claude 依頼 " + evil, "muse 質問 " + evil, "claude 質問への答え " + evil, "muse 返事: 試したが失敗した " + evil}
	if got := labels(v); !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
	if l := v.Open.Letters[0]; l.Open || l.Tone != "failed" || l.Said[3].Note != "claude はまだ読んでいません" || l.Said[3].NoteAt != "" || l.Said[0].NoteAt == "" {
		t.Fatalf("%+v", l)
	}
	for _, path := range []string{"/ui/mailbox", "/ui/mailbox" + key} {
		body := f.get(path)
		if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img") || !strings.Contains(body, "alert(1)") || strings.Contains(body, " style=") {
			t.Fatalf("%s:\n%s", path, body)
		}
	}
	if rec := f.post("/ui/mailbox"+key+"/cancel", nil); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "もうありません") {
		t.Fatalf("cancel of a closed letter = %d", rec.Code)
	}
	// An unknown letter is said to be missing beside the list, and no other one is shown for it.
	if v := data[inboxView](t, f, "/letters/nope", http.StatusNotFound); v.Open != nil || len(v.Threads) != 1 {
		t.Fatalf("%+v", v)
	}

	id = write(t, box, "claude", "send", map[string]any{"to": "muse", "subject": "s", "body": "b"})
	if rec := f.post("/ui/mailbox/letters/"+id+"/cancel", nil); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("cancel = %d", rec.Code)
	}
	for _, r := range inboxOf(t, f, "").Threads {
		if (r.Letter == id) != (r.Status == "取り消し") {
			t.Fatalf("the list must show the cancelled letter: %+v", r)
		}
	}
}

func TestMailboxUI_StopBlocksBothSides(t *testing.T) {
	f, box := newMailboxUI(t)
	if rec := f.post("/ui/mailbox/stop", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("stop = %d", rec.Code)
	}
	if inboxOf(t, f, "").StoppedAt == "" || agentsOf(t, f).StoppedAt == "" {
		t.Fatal("the page must say that it is stopped")
	}
	for agent, args := range map[string]string{"claude": `{"to":"muse","subject":"s","body":"b"}`, "muse": `{"subject":"s","body":"b"}`} {
		if _, err := box.Call(context.Background(), agent, "send", json.RawMessage(args)); err == nil {
			t.Fatalf("%s can still send", agent)
		}
	}
	if rec := f.post("/ui/mailbox/resume", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("resume = %d", rec.Code)
	}
	write(t, box, "muse", "send", map[string]any{"subject": "s", "body": "b"})
}

func TestMailboxUI_HostsAndWakes(t *testing.T) {
	f, box := newMailboxUI(t)
	ctx := context.Background()
	if inboxOf(t, f, "").Asking != 0 || agentsOf(t, f).Agents[1].Hosts != nil {
		t.Fatal("nothing to show yet")
	}
	if _, _, err := f.st.AskMailboxCallbackHost(ctx, "muse", "hooks.example.com", f.now); err != nil {
		t.Fatal(err)
	}
	host := url.Values{"agent": {"muse"}, "host": {"hooks.example.com"}}
	if h := agentsOf(t, f).Agents[1].Hosts; inboxOf(t, f, "").Asking != 1 || len(h) != 1 || h[0].Host != "hooks.example.com" || h[0].Allowed {
		t.Fatalf("%+v", h)
	}
	if rec := f.post("/ui/mailbox/hosts/allow", host); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	if h := agentsOf(t, f).Agents[1].Hosts; inboxOf(t, f, "").Asking != 0 || !h[0].Allowed || h[0].Subscriptions != nil {
		t.Fatalf("an answered request still asks: %+v", h)
	}
	if err := f.st.PutMailboxSubscription(ctx, store.MailboxSubscription{
		ID: "sub_1", Principal: "key:1", Agent: "muse", Name: "letter.received", URL: "https://hooks.example.com/x?token=PRIVATE", Secret: "whsec_PRIVATE",
		CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), FailedAt: f.now, LastError: "timeout",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddMailboxWake(ctx, store.MailboxWake{Agent: "muse", Via: "events", Cursor: 1, LetterID: "ltr_1", At: f.now, Outcome: "http_5xx"}); err != nil {
		t.Fatal(err)
	}
	v := agentsOf(t, f)
	if s := v.Agents[1].Hosts[0].Subscriptions; len(s) != 1 || s[0].Name != "新しい手紙" || s[0].Failed != "時間切れ" || s[0].DeliveredAt != "" {
		t.Fatalf("%+v", s)
	}
	if w := v.Wakes; len(w) != 1 || w[0].Agent != "muse" || w[0].Way != "MCP Events" || w[0].Outcome != "相手側の誤り" || w[0].Letter != "ltr_1" {
		t.Fatalf("%+v", w)
	}
	if strings.Contains(f.get("/ui/mailbox/agents"), "PRIVATE") {
		t.Fatal("the address or the secret is on the screen")
	}
	if rec := f.post("/ui/mailbox/hosts/remove", host); rec.Code != http.StatusNoContent {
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
	const address, token = "https://hooks.example.com/start/PRIVATE", "PRIVATE-token"
	for name, bad := range map[string]url.Values{
		"claude": form("claude", address, token), "name": form("Grok Bot", address, token), "http": form("grok-bot", "http://hooks.example.com/PRIVATE", token),
		"no token": form("grok-bot", address, " "), "two lines": form("grok-bot", address, "PRIVATE\nx"),
	} {
		rec := f.post("/ui/mailbox/starts", bad)
		if rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Body.String(), `{"error":"`) || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Fatalf("%s = %d\n%s", name, rec.Code, rec.Body)
		}
	}
	if len(box.Peers()) != 1 {
		t.Fatal("a refused entry added an agent")
	}

	if rec := f.post("/ui/mailbox/starts", form("grok-bot", address, "Bearer "+token)); rec.Code != http.StatusNoContent {
		t.Fatalf("register = %d\n%s", rec.Code, rec.Body)
	}
	if p := delivery("grok-bot"); p.Delivery != mailbox.DeliveryPost || p.WakeURL != address || p.WakeKey != token || p.WakePerDay == 0 {
		t.Fatal("the agent is not registered as entered")
	}
	if a := agentsOf(t, f).Agents[2]; a.Name != "grok-bot" || a.Start == nil || a.Start.Host != "hooks.example.com" || !a.Added {
		t.Fatalf("%+v", a)
	}
	if strings.Contains(f.get("/ui/mailbox/agents"), "PRIVATE") {
		t.Fatal("the URL or the token is on the screen")
	}
	if _, err := box.IssueKey(ctx, "grok-bot"); err != nil {
		t.Fatal(err)
	}
	write(t, box, "claude", "send", map[string]any{"to": "grok-bot", "subject": "s", "body": "b"})

	// Replaced, and still there after a restart.
	if rec := f.post("/ui/mailbox/starts", form("grok-bot", address+"/2", "second")); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	again := mailbox.New(mailbox.Config{Store: f.st, Peers: []mailbox.Peer{{Name: "muse"}}})
	if err := again.LoadStarts(ctx); err != nil || len(again.Peers()) != 2 || again.Peers()[1].WakeKey != "second" || delivery("grok-bot").WakeURL != address+"/2" {
		t.Fatalf("after the change: %v", err)
	}

	// Removing it takes only the URL. The agent goes with its own button, and with it its access.
	if _, err := box.IssueKey(ctx, "muse"); err != nil {
		t.Fatal(err)
	}
	f.post("/ui/mailbox/starts", form("muse", address, token))
	for _, agent := range []string{"grok-bot", "muse"} {
		if rec := f.post("/ui/mailbox/starts/remove", url.Values{"agent": {agent}}); rec.Code != http.StatusNoContent {
			t.Fatal(rec.Code)
		}
	}
	if keys, _ := box.Keys(ctx); len(box.Peers()) != 2 || delivery("muse").WakeKey != "" || delivery("grok-bot").WakeKey != "" || len(keys) != 2 {
		t.Fatalf("after the removal: %d agents, %d keys", len(box.Peers()), len(keys))
	}
	if rec := f.post("/ui/mailbox/starts/remove", url.Values{"agent": {"grok-bot"}}); rec.Code != http.StatusNotFound {
		t.Fatal(rec.Code)
	}
}

func TestMailboxUI_AddsAgents(t *testing.T) {
	f, box := newMailboxUI(t)
	form := func(agent, title string) url.Values { return url.Values{"agent": {agent}, "title": {title}} }
	for _, bad := range []url.Values{form("muse", ""), form("claude", ""), form("Bad Name", ""), form("ok", "a\nb")} {
		if rec := f.post("/ui/mailbox/agents/add", bad); rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Body.String(), `{"error":"`) {
			t.Fatalf("%v = %d\n%s", bad, rec.Code, rec.Body)
		}
	}
	for _, step := range []struct {
		path, agent, title string
		code               int
	}{
		{"add", "antigravity", "Google", http.StatusNoContent},
		{"title", "antigravity", "Google Antigravity", http.StatusNoContent},
		{"title", "muse", "x", http.StatusNotFound}, // it is in the configuration
		{"remove", "muse", "", http.StatusNotFound},
	} {
		if rec := f.post("/ui/mailbox/agents/"+step.path, form(step.agent, step.title)); rec.Code != step.code {
			t.Fatalf("%+v = %d\n%s", step, rec.Code, rec.Body)
		}
	}
	v := agentsOf(t, f).Agents
	if len(v) != 3 || v[2].Name != "antigravity" || v[2].Title != "Google Antigravity" || !v[2].Added || v[2].Dot != "off" || v[0].Added || v[1].Added {
		t.Fatalf("%+v", v)
	}
	if rec := f.post("/ui/mailbox/agents/remove", form("antigravity", "")); rec.Code != http.StatusNoContent || len(box.Peers()) != 1 {
		t.Fatal(rec.Code, box.Peers())
	}
}

// Letters of one conversation are one row and one page. The newest conversation is open at first.
func TestMailboxUI_Conversations(t *testing.T) {
	f, box := newMailboxUI(t)
	if v := inboxOf(t, f, ""); v.Threads == nil || len(v.Threads) != 0 || v.Open != nil {
		t.Fatalf("%+v", v)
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

	v := inboxOf(t, f, "")
	if len(v.Threads) != 2 || v.Threads[0].Letter != second || v.Threads[1].Subject != "other" {
		t.Fatalf("%+v", v.Threads)
	}
	both := []string{"claude 依頼 ONE", "claude 依頼 TWO"}
	for _, key := range []string{"", "/letters/" + first, "/letters/" + second} {
		if got := labels(inboxOf(t, f, key)); !reflect.DeepEqual(got, both) {
			t.Fatalf("%s: %q", key, got)
		}
	}
	if got := labels(inboxOf(t, f, "/letters/"+other)); !reflect.DeepEqual(got, []string{"muse 依頼 OTHER"}) {
		t.Fatalf("%q", got)
	}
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
	v := inboxOf(t, f, "")
	if r := v.Threads[0]; r.From != "muse" || r.To != "grok-bot" || r.By != "grok-bot" || r.Snippet != "WORLD" {
		t.Fatalf("%+v", r)
	}
	if got := labels(v); !reflect.DeepEqual(got, []string{"muse 依頼 HELLO", "grok-bot 返事: できた WORLD"}) {
		t.Fatalf("%q", got)
	}
	var names []string
	for _, a := range agentsOf(t, f).Agents {
		names = append(names, a.Name)
	}
	if !reflect.DeepEqual(names, []string{"claude", "muse", "grok-bot"}) {
		t.Fatal(names)
	}
}
