package attention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

func (f *fixture) request(method, path string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

func (f *fixture) pair(code string) *httptest.ResponseRecorder {
	return f.request("POST", "/display/pair", url.Values{"code": {code}}, nil)
}

func (f *fixture) startPairing(name string, showText bool) string {
	f.t.Helper()
	code, until, err := f.svc.StartDisplayPairing(context.Background(), name, showText)
	if err != nil {
		f.t.Fatal(err)
	}
	if !until.Equal(f.now.Add(10 * time.Minute)) {
		f.t.Fatalf("code is valid until %v", until)
	}
	return code
}

// screen returns the Cookie header of a newly paired display.
func (f *fixture) screen(name string, showText bool) map[string]string {
	f.t.Helper()
	rec := f.pair(f.startPairing(name, showText))
	if rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) != 1 {
		f.t.Fatalf("pair = %d %s", rec.Code, rec.Body)
	}
	c := rec.Result().Cookies()[0]
	return map[string]string{"Cookie": c.Name + "=" + c.Value}
}

func TestDisplay_PairingGivesAReadOnlyCookieOnce(t *testing.T) {
	f := newFixture(t, internalToken)
	code := f.startPairing("living-room", false)
	// People type codes in lower case, with spaces, and confuse similar letters.
	typed := strings.NewReplacer("0", "o", "1", "l", "-", " ").Replace(strings.ToLower(code))
	rec := f.pair(" " + typed + " ")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/display" {
		t.Fatalf("pair = %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	c := rec.Result().Cookies()[0]
	if c.Path != "/display" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 90*24*3600 {
		t.Fatalf("cookie = %+v", c)
	}
	if rec := f.pair(code); rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("second use = %d", rec.Code)
	}

	cookie := map[string]string{"Cookie": c.Name + "=" + c.Value}
	if rec := f.request("GET", "/display/api/state", nil, cookie); rec.Code != http.StatusOK {
		t.Fatalf("state = %d", rec.Code)
	}
	// Read-only: it neither sends notifications nor signs in anywhere else.
	if r := f.send(f.mux, "/notify", c.Value, `{"kind":"done","text":"x"}`); r.code != http.StatusUnauthorized {
		t.Fatalf("display token sent a notification: %d", r.code)
	}
	f.now = f.now.Add(90 * 24 * time.Hour)
	if rec := f.request("GET", "/display/api/state", nil, cookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired cookie = %d", rec.Code)
	}
	// The expired screen does not block its own name.
	f.screen("living-room", false)
}

func TestDisplay_CodesThatDoNotWork(t *testing.T) {
	f := newFixture(t, internalToken)
	ctx := context.Background()
	old := f.startPairing("desk", false)
	replaced := f.startPairing("desk", true)
	for name, code := range map[string]string{"empty": "", "wrong": "ZZZZ-ZZZZ", "replaced": old} {
		if rec := f.pair(code); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `name="code"`) {
			t.Fatalf("%s code = %d", name, rec.Code)
		}
	}
	f.now = f.now.Add(10 * time.Minute)
	if rec := f.pair(replaced); rec.Code != http.StatusForbidden {
		t.Fatalf("late code = %d", rec.Code)
	}
	if _, _, err := f.svc.StartDisplayPairing(ctx, "Bad Name", false); !errors.Is(err, ErrDeviceName) {
		t.Fatalf("bad name: %v", err)
	}
	f.screen("desk", false)
	if _, _, err := f.svc.StartDisplayPairing(ctx, "desk", false); !errors.Is(err, store.ErrAttentionNameTaken) {
		t.Fatalf("name in use: %v", err)
	}
	if _, err := f.svc.IssueDisplayToken(ctx, "desk", false); !errors.Is(err, store.ErrAttentionNameTaken) {
		t.Fatalf("name in use: %v", err)
	}
}

func TestDisplay_OneCodeConnectsOneScreen(t *testing.T) {
	f := newFixture(t, internalToken)
	code := f.startPairing("desk", false)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if f.pair(code).Code == http.StatusSeeOther {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d screens connected", ok)
	}
}

type stateBody struct {
	Counts  map[string]int   `json:"counts"`
	Items   []map[string]any `json:"items"`
	Working []map[string]any `json:"working"`
}

func (f *fixture) state(headers map[string]string) (stateBody, *httptest.ResponseRecorder) {
	f.t.Helper()
	rec := f.request("GET", "/display/api/state", nil, headers)
	var s stateBody
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &s) != nil {
		f.t.Fatalf("state = %d %s", rec.Code, rec.Body)
	}
	return s, rec
}

func keys(m map[string]any) string { return strings.Join(slices.Sorted(maps.Keys(m)), ",") }

func TestDisplay_StateHoldsNothingPrivate(t *testing.T) {
	f := newFixture(t, internalToken)
	f.node(fmt.Sprintf(`{"source":{"node":"pc","client":"codex","session":"SECRET-session","label":"site"},"kind":"blocked","needs":"info",
		"text":"SECRET-text","body":"SECRET-body","ref":"SECRET-ref","expected_at":%d}`, f.now.Unix()+600))
	f.now = f.now.Add(time.Minute)
	f.node(fmt.Sprintf(`{"source":{"node":"pc","client":"claude-code","session":"SECRET-2"},"kind":"running","text":"SECRET-running","expected_at":%d}`, f.now.Unix()+900))
	f.device(`{"kind":"done","text":"SECRET-done"}`)

	s, rec := f.state(f.screen("hall", false))
	if strings.Contains(rec.Body.String(), "SECRET") || strings.Contains(rec.Body.String(), "principal") {
		t.Fatalf("private data on a public screen: %s", rec.Body)
	}
	if s.Counts["blocked"] != 1 || s.Counts["failed"] != 0 || s.Counts["done"] != 1 || len(s.Items) != 2 || len(s.Working) != 1 {
		t.Fatalf("state = %+v", s)
	}
	it := s.Items[0]
	if keys(it) != "expected_at,kind,label,needs,waiting_since" || it["kind"] != "blocked" || it["label"] != "site" || it["needs"] != "info" ||
		int64(it["waiting_since"].(float64)) != f.now.Unix()-60 {
		t.Fatalf("item = %v", it)
	}
	// Without a label the place stands in, never the session.
	if w := s.Working[0]; keys(w) != "expected_at,label,since,state" || w["label"] != "pc/claude-code" || w["state"] != "running" {
		t.Fatalf("working = %v", w)
	}

	s, rec = f.state(f.screen("desk", true))
	if s.Items[0]["text"] != "SECRET-text" || strings.Contains(rec.Body.String(), "SECRET-body") || strings.Contains(rec.Body.String(), "SECRET-ref") || strings.Contains(rec.Body.String(), "SECRET-running") {
		t.Fatalf("private screen: %s", rec.Body)
	}
}

func TestDisplay_LongListsAreCutButCounted(t *testing.T) {
	f := newFixture(t, internalToken)
	f.device(`{"kind":"blocked","text":"first question"}`)
	first := f.now
	f.now = f.now.Add(time.Minute)
	f.device(`{"kind":"blocked","text":"changed question"}`)
	for i := range displayItems + 2 {
		f.now = f.now.Add(time.Second)
		f.node(fmt.Sprintf(`{"source":{"node":"pc","client":"codex","session":"%d"},"kind":"blocked","text":"x"}`, i))
	}
	s, _ := f.state(f.screen("hall", false))
	if len(s.Items) != displayItems || s.Counts["blocked"] != displayItems+3 {
		t.Fatalf("%d items, counts %v", len(s.Items), s.Counts)
	}
	// Asking again does not restart the wait.
	if got := int64(s.Items[0]["waiting_since"].(float64)); s.Items[0]["label"] != "printer" || got != first.Unix() {
		t.Fatalf("first = %v, want since %d", s.Items[0], first.Unix())
	}
}

func TestDisplay_StateNeedsADisplayToken(t *testing.T) {
	f := newFixture(t, internalToken)
	raw, err := f.svc.IssueDisplayToken(context.Background(), "m5stack", false)
	if err != nil {
		t.Fatal(err)
	}
	f.state(map[string]string{"Authorization": "Bearer " + raw})
	for name, h := range map[string]map[string]string{
		"nothing":      nil,
		"device token": {"Authorization": "Bearer " + f.dev},
		"made up":      {"Authorization": "Bearer " + displayTokenPrefix + strings.Repeat("0", 64)},
		"empty cookie": {"Cookie": displayCookie + "="},
	} {
		if rec := f.request("GET", "/display/api/state", nil, h); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "counts") {
			t.Fatalf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	toks, _ := f.st.ListAttentionTokens(context.Background())
	for _, tok := range toks {
		if tok.Name == "m5stack" {
			_ = f.st.RevokeAttentionToken(context.Background(), tok.TokenID)
		}
	}
	if rec := f.request("GET", "/display/api/state", nil, map[string]string{"Authorization": "Bearer " + raw}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked = %d", rec.Code)
	}
}

func TestDisplay_ETagChangesOnlyWithTheContent(t *testing.T) {
	f := newFixture(t, internalToken)
	cookie := f.screen("hall", false)
	f.node(`{"source":{"node":"pc","client":"codex","session":"1","label":"job"},"kind":"running"}`)
	_, rec := f.state(cookie)
	tag := rec.Header().Get("ETag")
	poll := func() *httptest.ResponseRecorder {
		return f.request("GET", "/display/api/state", nil, map[string]string{"Cookie": cookie["Cookie"], "If-None-Match": tag})
	}
	f.now = f.now.Add(time.Hour)
	if rec := poll(); tag == "" || rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != tag {
		t.Fatalf("unchanged = %d tag=%q body=%q", rec.Code, tag, rec.Body)
	}
	// Silence is news: the source turns "unknown" without any event.
	f.now = f.now.Add(time.Hour + time.Second)
	if rec := poll(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unknown"`) {
		t.Fatalf("stale = %d %s", rec.Code, rec.Body)
	}
	tag = "W/" + f.request("GET", "/display/api/state", nil, cookie).Header().Get("ETag") // as a proxy may rewrite it
	if rec := poll(); rec.Code != http.StatusNotModified {
		t.Fatalf("weak tag = %d", rec.Code)
	}
	f.device(`{"kind":"blocked","text":"x"}`)
	if rec := poll(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"printer"`) {
		t.Fatalf("new item = %d %s", rec.Code, rec.Body)
	}
	// A day of silence takes it off the wall.
	f.now = f.now.Add(24 * time.Hour)
	if s, _ := f.state(cookie); len(s.Working) != 0 || len(s.Items) != 1 {
		t.Fatalf("next day = %+v", s)
	}
}

func TestDisplay_PageWithoutPairingShowsOnlyTheForm(t *testing.T) {
	f := newFixture(t, internalToken)
	f.device(`{"kind":"blocked","text":"SECRET"}`)
	form := f.request("GET", "/display", nil, nil)
	board := f.request("GET", "/display", nil, f.screen("hall", false))
	for name, rec := range map[string]*httptest.ResponseRecorder{"form": form, "board": board} {
		csp := rec.Header().Get("Content-Security-Policy")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "SECRET") || !strings.Contains(csp, "default-src 'none'") ||
			strings.Contains(csp, "unsafe") || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s = %d %v", name, rec.Code, rec.Header())
		}
	}
	if !strings.Contains(form.Body.String(), `name="code"`) || strings.Contains(board.Body.String(), `name="code"`) || !strings.Contains(board.Body.String(), `id="board"`) {
		t.Fatal("the form is for new screens, the board for paired ones")
	}
	// The page reloads itself when the gateway serves a newer one.
	_, rec := f.state(f.screen("desk", false))
	if v := rec.Header().Get("X-Page-Version"); v == "" || !strings.Contains(board.Body.String(), `data-version="`+v+`"`) {
		t.Fatalf("page version %q is not in the page", v)
	}
}
