package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const testCSRF = "csrf-token-of-the-session"

type attUI struct {
	t    *testing.T
	st   *store.Store
	attn *attention.Service
	mux  *http.ServeMux
	ui   *Server
	now  time.Time
}

func newAttUI(t *testing.T) *attUI {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &attUI{t: t, st: st, mux: http.NewServeMux(), now: time.Unix(1_800_000_000, 0)}
	clock := func() time.Time { return f.now }
	f.attn = attention.New(attention.Config{Store: st, Clock: clock})
	f.attn.RegisterPublicRoutes(f.mux)
	oidc := &fakeOIDC{sub: "owner-sub"}
	ui := NewServer(Config{
		IssuerURL: "https://gw.example.test", AllowedGoogleSub: "owner-sub", Store: st, OIDC: oidc, Clock: clock,
		Registry: registry.New(registry.Config{}), Attention: f.attn, AttentionStale: 2 * time.Hour,
	})
	f.ui = ui
	ui.RegisterRoutes(f.mux)
	oauthSrv := oauth.NewServer(oauth.Config{IssuerURL: "https://gw.example.test", AllowedGoogleSub: "owner-sub", Store: st, OIDC: oidc})
	oauthSrv.SetUICallback(ui.HandleCallback)
	oauthSrv.RegisterRoutes(f.mux)
	if err := st.CreateUISession(context.Background(), store.UISession{
		SessionHash: hashToken("sess"), Subject: "owner-sub", CSRFToken: testCSRF, ExpiresAt: f.now.Add(10 * 24 * time.Hour), CreatedAt: f.now,
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *attUI) do(method, path string, form url.Values, signedIn bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if signedIn {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sess"})
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}
func (f *attUI) get(path string) string {
	f.t.Helper()
	rec := f.do("GET", path, nil, true)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
	}
	if !strings.HasSuffix(strings.TrimSpace(rec.Body.String()), "</html>") {
		f.t.Fatalf("GET %s is cut off:\n%s", path, rec.Body)
	}
	return rec.Body.String()
}
func (f *attUI) post(path string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", testCSRF)
	return f.do("POST", path, form, true)
}

// event records an event at the current time; source is <node>/<client>/<session>.
func (f *attUI) event(source, kind, text string, edit ...func(*store.AttentionEvent)) store.AttentionResult {
	f.t.Helper()
	ev := store.AttentionEvent{
		Principal: "node", EventID: fmt.Sprintf("%s-%d-%s-%s", source, f.now.UnixNano(), kind, text), SourceID: source, Label: "label of " + source,
		Kind: kind, Text: text, ContentType: "text/plain", WarningsJSON: "[]",
	}
	for _, e := range edit {
		e(&ev)
	}
	res, err := f.st.RecordAttentionEvent(context.Background(), ev, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func inOrder(t *testing.T, body string, parts ...string) {
	t.Helper()
	rest := body
	for _, p := range parts {
		i := strings.Index(rest, p)
		if i < 0 {
			t.Fatalf("%q is missing or out of order in:\n%s", p, body)
		}
		rest = rest[i+len(p):]
	}
}

func TestAttentionUI_EveryRouteNeedsTheOwner(t *testing.T) {
	f := newAttUI(t)
	item := f.event("pc/codex/1", "blocked", "PRIVATE").OpenedItemID
	for _, path := range []string{"/ui/attention?item=" + item, "/ui/attention/history", "/ui/attention/event?principal=node&id=x", "/ui/attention/devices"} {
		rec := f.do("GET", path, nil, false)
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != "/ui/login?next="+url.QueryEscape(path) || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Fatalf("%s: %d %q", path, rec.Code, loc)
		}
	}
	if _, err := f.attn.IssueDeviceToken(context.Background(), "existing"); err != nil {
		t.Fatal(err)
	}
	toks, _ := f.st.ListAttentionTokens(context.Background())
	posts := []string{"/ui/attention/items/" + item + "/resolve", "/ui/attention/devices", "/ui/attention/devices/" + toks[0].TokenID + "/revoke", "/ui/attention/displays"}
	for _, path := range posts {
		form := url.Values{"csrf_token": {testCSRF}, "name": {"printer"}, "how": {"token"}}
		if rec := f.do("POST", path, form, false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without session = %d", path, rec.Code)
		}
		for _, bad := range []string{"", "wrong"} {
			form.Set("csrf_token", bad)
			if rec := f.do("POST", path, form, true); rec.Code != http.StatusForbidden {
				t.Fatalf("%s with csrf %q = %d", path, bad, rec.Code)
			}
		}
	}
	if items, _ := f.st.ListOpenAttentionItems(context.Background()); len(items) != 1 {
		t.Fatal("a refused request resolved the item")
	}
	if toks, _ := f.st.ListAttentionTokens(context.Background()); len(toks) != 1 {
		t.Fatal("a refused request issued or revoked a token")
	}
}

// Tapping a notification while signed out must end on the item, not on the dashboard.
func TestAttentionUI_LoginReturnsToTheItem(t *testing.T) {
	f := newAttUI(t)
	want := "/ui/attention?item=0123456789abcdef0123456789abcdef"
	loc := f.do("GET", want, nil, false).Header().Get("Location")
	google, _ := url.Parse(f.do("GET", loc, nil, false).Header().Get("Location"))
	rec := f.do("GET", "/oauth/google/callback?code=c&state="+url.QueryEscape(google.Query().Get("state")), nil, false)
	if got := rec.Header().Get("Location"); got != want {
		t.Fatalf("returned to %q, want %q", got, want)
	}
}

func TestAttentionUI_ListSaysWhereToGoAndWhatToAnswer(t *testing.T) {
	f := newAttUI(t)
	if body := f.get("/ui/attention"); !strings.Contains(body, "待っているものはありません") {
		t.Fatal("empty list must say so")
	}
	f.event("laptop/claude-code/s1", "done", "レポート完成")
	f.now = f.now.Add(5 * time.Minute)
	f.event("win11-dev/codex/s2", "blocked", "配色は?", func(e *store.AttentionEvent) { e.Needs = "decide"; e.Ref = "repo@main" })
	f.now = f.now.Add(12 * time.Minute)
	body := f.get("/ui/attention")
	inOrder(t, body, "<title>(2)", "確認待ち", "label of win11-dev/codex/s2", "win11-dev", "codex", "配色は?", "repo@main", "12分", "完了", "レポート完成", "17分")
	if !strings.Contains(body, "判断") {
		t.Fatal("needs must be shown")
	}
}

func TestAttentionUI_LinksToTheConversation(t *testing.T) {
	f := newAttUI(t)
	it := f.event("pyramid/codex/0199-a", "done", "x")
	for _, s := range []string{"pyramid/claude-code/s", "pyramid/codex/a b", "pyramid/codex", "../codex/x", "pyramid/codex/a/b"} {
		f.event(s, "done", "x")
	}
	if strings.Contains(f.get("/ui/attention"), "Muxerdeck で会話を開く") {
		t.Error("no links without mcp-talk")
	}
	f.ui.talkURL = "https://gw.example.test:8444"
	const link = `<a href="https://gw.example.test:8444/c/pyramid/codex/0199-a">Muxerdeck で会話を開く</a>`
	if body := f.get("/ui/attention"); strings.Count(body, "Muxerdeck で会話を開く") != 1 || !strings.Contains(body, link) {
		t.Error("exactly the Codex conversation has a link")
	}
	if body := f.get("/ui/attention?item=" + it.OpenedItemID); strings.Count(body, link) != 2 {
		t.Error("the page that a notification opens needs it too")
	}
}

func TestAttentionUI_ReceivedTextIsNeverMarkup(t *testing.T) {
	f := newAttUI(t)
	const evil = `"><script>alert(1)</script><img src=x onerror=alert(2)>`
	res := f.event("pc/codex/1", "blocked", evil, func(e *store.AttentionEvent) {
		e.Label, e.Body, e.Ref, e.ContentType, e.EventID = evil, evil, "javascript:alert(3)", "text/markdown", evil
		e.WarningsJSON = `[{"code":"field_ignored","field":"\u003cscript\u003e","message":"m"}]`
	})
	for _, path := range []string{"/ui/attention", "/ui/attention?item=" + res.OpenedItemID, "/ui/attention/history", "/ui/attention/event?principal=node&id=" + url.QueryEscape(evil)} {
		rec := f.do("GET", path, nil, true)
		body := rec.Body.String()
		if strings.Contains(body, "<script>") || strings.Contains(body, "<img") || strings.Contains(body, `href="javascript:`) || !strings.Contains(body, "alert(1)") {
			t.Fatalf("%s:\n%s", path, body)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		nonce := regexp.MustCompile(`script-src 'nonce-([^']+)'`).FindStringSubmatch(csp)
		if nonce == nil || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") || !strings.Contains(body, `nonce="`+nonce[1]+`"`) {
			t.Fatalf("CSP = %q", csp)
		}
		if rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(body, " style=") {
			t.Fatalf("%s: headers %v", path, rec.Header())
		}
	}
}

func TestAttentionUI_Resolve(t *testing.T) {
	f := newAttUI(t)
	item := f.event("pc/codex/1", "blocked", "x").OpenedItemID
	if !strings.Contains(f.get("/ui/attention"), `action="/ui/attention/items/`+item+`/resolve"`) {
		t.Fatal("no resolve button")
	}
	for range 2 { // a second tap is harmless
		if rec := f.post("/ui/attention/items/"+item+"/resolve", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/attention" {
			t.Fatalf("resolve = %d %s", rec.Code, rec.Header().Get("Location"))
		}
	}
	if it, err := f.st.GetAttentionItem(context.Background(), item); err != nil || it.Resolution != "human" {
		t.Fatalf("item = %+v err=%v", it, err)
	}
	if rec := f.post("/ui/attention/items/nope/resolve", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown item = %d", rec.Code)
	}
	// The link of an old notification still explains itself.
	body := f.get("/ui/attention?item=" + item)
	if !strings.Contains(body, "解決済み") || strings.Contains(body, "/resolve\"") {
		t.Fatalf("resolved item:\n%s", body)
	}
	if !strings.Contains(f.get("/ui/attention?item=nope"), "見つかりません") {
		t.Fatal("an unknown item must not look like an empty list")
	}
}

func TestAttentionUI_DetailShowsBodyWarningsAndDelivery(t *testing.T) {
	f := newAttUI(t)
	ctx := context.Background()
	item := f.event("pc/codex/1", "blocked", "x", func(e *store.AttentionEvent) {
		e.Body = "FULL BODY"
		e.WarningsJSON = `[{"code":"needs_defaulted","field":"needs","message":"直し方の説明"}]`
	}).OpenedItemID
	if err := f.st.PlanAttentionDeliveries(ctx, f.now, store.AttentionDeliveryPlan{}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.FinishAttentionDelivery(ctx, item, "push", "failed", time.Time{}, "HTTP 403"); err != nil {
		t.Fatal(err)
	}
	list := f.get("/ui/attention")
	if strings.Contains(list, "FULL BODY") || !strings.Contains(list, "スマホに届いていません") {
		t.Fatalf("list:\n%s", list)
	}
	// A later success is what counts: the phone did ring.
	later := f.event("pc/codex/2", "blocked", "y").OpenedItemID
	if err := f.st.PlanAttentionDeliveries(ctx, f.now, store.AttentionDeliveryPlan{}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.FinishAttentionDelivery(ctx, later, "push", "sent", time.Time{}, "HTTP 500"); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.get("/ui/attention"), "スマホに届いていません"); n != 1 {
		t.Fatalf("%d items are said to be undelivered, want 1", n)
	}
	inOrder(t, f.get("/ui/attention?item="+item), "FULL BODY", "直し方の説明", "HTTP 403")
	inOrder(t, f.get("/ui/attention/history"), "警告 1", "失敗")
}

func TestAttentionUI_HistoryPages(t *testing.T) {
	f := newAttUI(t)
	const total = 2*historyPageSize + 7
	for i := range total { // many share one second
		f.now = time.Unix(1_800_000_000+int64(i/30), 0)
		f.event("pc/codex/1", "info", fmt.Sprintf("entry-%03d.", i))
	}
	next := regexp.MustCompile(`href="(/ui/attention/history\?before=[^"]+)"`)
	path, seen := "/ui/attention/history", []string{}
	for page := 0; path != ""; page++ {
		if page > 5 {
			t.Fatal("endless pages")
		}
		body := f.get(path)
		for _, m := range regexp.MustCompile(`>(entry-\d+)\.<`).FindAllStringSubmatch(body, -1) {
			seen = append(seen, m[1])
		}
		path = ""
		if m := next.FindStringSubmatch(body); m != nil {
			path = strings.ReplaceAll(m[1], "&amp;", "&")
		}
	}
	if len(seen) != total {
		t.Fatalf("saw %d entries, want %d", len(seen), total)
	}
	for i, got := range seen {
		if want := fmt.Sprintf("entry-%03d", total-1-i); got != want {
			t.Fatalf("entry %d = %s, want %s", i, got, want)
		}
	}
	if rec := f.do("GET", "/ui/attention/history?before=garbage", nil, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad cursor = %d", rec.Code)
	}
	if rec := f.do("GET", "/ui/attention/event?principal=node&id=nope", nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown event = %d", rec.Code)
	}
}

func TestAttentionUI_Devices(t *testing.T) {
	f := newAttUI(t)
	notify := func(token, body string) int {
		req := httptest.NewRequest("POST", "/notify", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		return rec.Code
	}
	rec := f.post("/ui/attention/devices", url.Values{"name": {"printer-1"}})
	token := regexp.MustCompile(`mgd_[0-9a-f]{64}`).FindString(rec.Body.String())
	if rec.Code != http.StatusOK || token == "" || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "https://gw.example.test/notify") {
		t.Fatalf("issue = %d:\n%s", rec.Code, rec.Body)
	}
	if got := notify(token, `{"kind":"done","text":"ok"}`); got != http.StatusAccepted {
		t.Fatalf("new token = %d", got)
	}
	if got := notify(token, `{"kind":"nonsense"}`); got != http.StatusBadRequest {
		t.Fatalf("bad kind = %d", got)
	}
	inOrder(t, f.get("/ui/attention/history"), "device:printer-1", "kind は")
	page := f.get("/ui/attention/devices")
	if strings.Contains(page, "mgd_") || strings.Contains(page, hashToken(token)) || !strings.Contains(page, "printer-1") {
		t.Fatalf("the token must be shown once:\n%s", page)
	}
	for name, want := range map[string]int{"printer-1": http.StatusConflict, "Bad Name": http.StatusBadRequest, "": http.StatusBadRequest} {
		if rec := f.post("/ui/attention/devices", url.Values{"name": {name}}); rec.Code != want || strings.Contains(rec.Body.String(), "mgd_") {
			t.Fatalf("%q = %d, want %d", name, rec.Code, want)
		}
	}
	toks, _ := f.st.ListAttentionTokens(context.Background())
	revoke := "/ui/attention/devices/" + toks[0].TokenID + "/revoke"
	if !strings.Contains(page, `action="`+revoke+`"`) {
		t.Fatal("no revoke button")
	}
	if rec := f.post(revoke, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if got := notify(token, `{"kind":"done","text":"ok"}`); got != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d", got)
	}
	if rec := f.post(revoke, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second revoke = %d", rec.Code)
	}
	if rec := f.post("/ui/attention/devices", url.Values{"name": {"printer-1"}}); rec.Code != http.StatusOK {
		t.Fatalf("reissue = %d", rec.Code)
	}
}

func TestAttentionUI_Displays(t *testing.T) {
	f := newAttUI(t)
	rec := f.post("/ui/attention/displays", url.Values{"name": {"hall"}, "how": {"code"}})
	code := regexp.MustCompile(`[0-9A-Z]{4}-[0-9A-Z]{4}`).FindString(rec.Body.String())
	if rec.Code != http.StatusOK || code == "" || !strings.Contains(rec.Body.String(), "https://gw.example.test/display") {
		t.Fatalf("code = %d:\n%s", rec.Code, rec.Body)
	}
	if strings.Contains(f.get("/ui/attention/devices"), code) {
		t.Fatal("the code must be shown once")
	}
	if rec := f.do("POST", "/display/pair", url.Values{"code": {code}}, false); rec.Code != http.StatusSeeOther {
		t.Fatalf("pair = %d", rec.Code)
	}
	rec = f.post("/ui/attention/displays", url.Values{"name": {"m5stack"}, "how": {"token"}, "show_text": {"1"}})
	token := regexp.MustCompile(`mgv_[0-9a-f]{64}`).FindString(rec.Body.String())
	if rec.Code != http.StatusOK || token == "" || !strings.Contains(rec.Body.String(), "/display/api/state") {
		t.Fatalf("token = %d:\n%s", rec.Code, rec.Body)
	}
	page := f.get("/ui/attention/devices")
	inOrder(t, page, "hall", "内容は出さない", "期限", "m5stack", "内容も出す")
	if strings.Contains(page, "mgv_") {
		t.Fatal("the token must be shown once")
	}
	toks, _ := f.st.ListAttentionTokens(context.Background())
	for _, tok := range toks {
		if tok.Kind != "display" || tok.ShowText != (tok.Name == "m5stack") || tok.ExpiresAt.IsZero() != (tok.Name == "m5stack") {
			t.Fatalf("token = %+v", tok)
		}
	}
	for name, want := range map[string]int{"hall": http.StatusConflict, "Bad Name": http.StatusBadRequest} {
		for _, how := range []string{"code", "token"} {
			if rec := f.post("/ui/attention/displays", url.Values{"name": {name}, "how": {how}}); rec.Code != want {
				t.Fatalf("%s %q = %d, want %d", how, name, rec.Code, want)
			}
		}
	}
}

func TestTimeline_Spans(t *testing.T) {
	const h = 3600
	type mark = store.AttentionMark
	at := func(v int64) time.Time { return time.Unix(v, 0) }
	m := func(kind string, v int64) mark { return mark{Kind: kind, OccurredAt: at(v)} }
	for name, c := range map[string]struct {
		marks []mark
		want  string
	}{
		"work, question, answer, end": {[]mark{m("running", 0), m("blocked", h), m("running", 2*h), m("done", 3*h)}, "running 0-60 blocked 60-120 running 120-180 done@180"},
		"reports join into one bar":   {[]mark{m("running", 0), m("info", h), m("running", 2*h), m("closed", 3*h)}, "running 0-180 closed@180"},
		"silence becomes unknown":     {[]mark{m("running", 0), m("info", h), m("info", 5*h)}, "running 0-180 unknown 180-300 running 300-420 unknown 420-600"},
		"waiting never goes stale":    {[]mark{m("blocked", 0)}, "blocked 0-600"},
		"the human closes the wait":   {[]mark{{Kind: "blocked", OccurredAt: at(0), HumanResolvedAt: at(h)}, m("running", 9*h)}, "blocked 0-60 running 540-600"},
		"a result is a point":         {[]mark{m("failed", h), m("info", 2*h), m("done", 3*h)}, "failed@60 done@180"},
		"info alone draws nothing":    {[]mark{m("info", h)}, ""},
	} {
		spans, points := timelineSpans(c.marks, at(10*h), 2*time.Hour)
		var got []string
		i, j := 0, 0
		for i < len(spans) || j < len(points) {
			if j == len(points) || i < len(spans) && spans[i].From.Before(points[j].At) {
				got = append(got, fmt.Sprintf("%s %d-%d", spans[i].Kind, spans[i].From.Unix()/60, spans[i].To.Unix()/60))
				i++
			} else {
				got = append(got, fmt.Sprintf("%s@%d", points[j].Kind, points[j].At.Unix()/60))
				j++
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, s, c.want)
		}
	}
}

func TestTimeline_Geometry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ago := func(h float64) time.Time { return now.Add(-time.Duration(h * float64(time.Hour))) }
	src := func(id, state string, at, last time.Time) store.AttentionSource {
		return store.AttentionSource{SourceID: id, State: state, StateAt: at, LastEventAt: last}
	}
	tl := buildTimeline([]store.AttentionSource{
		src("a/b/wait", "blocked", ago(30), ago(30)),
		src("a/b/old", "done", ago(30), ago(30)),
		src("a/b/quiet", "running", ago(5), ago(3)),
		src("a/b/info", "running", time.Time{}, ago(1)),
	}, map[string][]store.AttentionMark{
		"a/b/wait":  {{Kind: "blocked", OccurredAt: ago(30), ExpectedAt: now.Add(99 * time.Hour)}},
		"a/b/old":   {{Kind: "done", OccurredAt: ago(30)}},
		"a/b/quiet": {{Kind: "running", OccurredAt: ago(5), ExpectedAt: now.Add(time.Hour)}, {Kind: "info", OccurredAt: ago(3)}},
	}, now, 6, 2*time.Hour)
	got := ""
	for _, r := range tl.Rows {
		got += r.State
		for _, s := range append(r.Spans, r.Points...) {
			got += fmt.Sprintf(" %s@%s+%s", s.Kind, s.X, s.Width)
		}
		got += "\n"
	}
	// Six of seven parts are the past, so "now" is at 85.71%. Nothing may leave 0-100%.
	want := "blocked blocked@0.00%+85.71% expected@85.71%+14.29%\n" +
		"done\n" +
		"unknown running@14.29%+57.14% unknown@71.43%+14.29%\n" +
		"info\n"
	if got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

func TestAttentionUI_Timeline(t *testing.T) {
	f := newAttUI(t)
	f.event("pc/codex/long", "blocked", "x") // waits since before the window
	f.event("pc/codex/old", "done", "seen")
	f.now = f.now.Add(48 * time.Hour)
	f.event("pc/codex/live", "running", "", func(e *store.AttentionEvent) { e.ExpectedAt = f.now.Add(4 * time.Hour) })
	f.now = f.now.Add(time.Hour)
	body := f.get("/ui/attention")
	timeline := body[strings.Index(body, `id="timeline"`):]
	inOrder(t, timeline, "label of pc/codex/live", "作業中", "見込み", "label of pc/codex/long", "確認待ち")
	f.now = f.now.Add(90 * time.Minute)
	body = f.get("/ui/attention?hours=6")
	if timeline = body[strings.Index(body, `id="timeline"`):]; !strings.Contains(timeline, "不明") {
		t.Fatalf("a silent source must be shown as unknown:\n%s", timeline)
	}
	if rec := f.do("GET", "/ui/attention?hours=99999999", nil, true); rec.Code != http.StatusOK {
		t.Fatalf("odd hours = %d", rec.Code)
	}
}
