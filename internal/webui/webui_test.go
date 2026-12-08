package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

type fakeOIDC struct {
	sub string
}

func (f *fakeOIDC) AuthCodeURL(state, nonce string) string {
	return "https://accounts.google.com/o/oauth2/v2/auth?state=" + url.QueryEscape(state) + "&nonce=" + url.QueryEscape(nonce)
}

func (f *fakeOIDC) ExchangeAndVerify(_ context.Context, _ string, expectedNonce string) (oauth.OIDCIdentity, error) {
	return oauth.OIDCIdentity{Subject: f.sub, Nonce: expectedNonce}, nil
}

type fakeProber struct{}

func (fakeProber) Probe(_ context.Context, _, _ string) (registry.ProbeResult, error) {
	return registry.ProbeResult{Tools: []registry.ToolDef{{Name: "status"}}}, nil
}

func newTestStack(t *testing.T, oidcSub string) (*http.ServeMux, *registry.Registry, *fakeOIDC) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	oidc := &fakeOIDC{sub: oidcSub}
	oauthSrv := oauth.NewServer(oauth.Config{
		IssuerURL:        "https://gw.example.test",
		AllowedGoogleSub: "owner-sub",
		Store:            st,
		OIDC:             oidc,
	})
	reg := registry.New(registry.Config{
		Prober:        fakeProber{},
		ProbeTimeout:  time.Second,
		InternalToken: "node-secret",
	})
	uiSrv := NewServer(Config{
		IssuerURL:        "https://gw.example.test",
		AllowedGoogleSub: "owner-sub",
		InternalToken:    "node-secret",
		Store:            st,
		OIDC:             oidc,
		Registry:         reg,
	})
	oauthSrv.SetUICallback(uiSrv.HandleCallback)

	mux := http.NewServeMux()
	oauthSrv.RegisterRoutes(mux)
	uiSrv.RegisterRoutes(mux)
	return mux, reg, oidc
}

func TestWebUIGoogleOIDCGatekeeperAndProxy(t *testing.T) {
	mux, reg, oidc := newTestStack(t, "owner-sub")

	// Upstream backend UI mock (simulates node-agent /ui/broker)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-secret" {
			http.Error(w, "missing internal auth", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Cookie") != "" {
			http.Error(w, "session cookie leaked!", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path})
	}))
	defer upstream.Close()

	if err := reg.RegisterOrHeartbeat(registry.RegisterRequest{
		Name:   "broker",
		URL:    upstream.URL + "/mcp/broker",
		UIURL:  upstream.URL + "/ui/broker",
		TTLSec: 60,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Wait briefly for async probe to mark Online
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.GetServerUIURL("broker"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Unauthenticated requests are strictly blocked
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/ui/", nil))
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/ui/login") {
		t.Fatalf("expected 302 to /ui/login, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/ui/api/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /ui/api/status, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/ui/proxy/broker/api/state", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /ui/proxy/broker/api/state, got %d", rec.Code)
	}

	// 2. Attacker Google sub is rejected with 403 and no cookie
	oidc.sub = "attacker-sub"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/ui/login", nil))
	loc, _ := url.Parse(rec.Header().Get("Location"))
	attackerState := loc.Query().Get("state")

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/google/callback?code=c1&state="+url.QueryEscape(attackerState), nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for attacker sub, got %d", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatalf("expected zero cookies for attacker")
	}

	// 3. Replaying consumed state fails with 400
	oidc.sub = "owner-sub"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/google/callback?code=c1&state="+url.QueryEscape(attackerState), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on state replay, got %d", rec.Code)
	}

	// 4. Owner Google sub succeeds, mints HttpOnly/Secure/SameSite=Lax cookie
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/ui/login", nil))
	loc, _ = url.Parse(rec.Header().Get("Location"))
	ownerState := loc.Query().Get("state")

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/google/callback?code=c2&state="+url.QueryEscape(ownerState), nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/ui/" {
		t.Fatalf("expected 302 to /ui/, got %d %q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("unexpected session cookie: %+v", cookies)
	}
	sessCookie := cookies[0]

	// 5. Authenticated /ui/api/status returns broker with proxy_path
	req := httptest.NewRequest("GET", "/ui/api/status", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/ui/proxy/broker/") {
		t.Fatalf("unexpected /ui/api/status: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Authenticated reverse proxy forwards to upstream, strips Cookie, injects internal auth
	req = httptest.NewRequest("GET", "/ui/proxy/broker/api/state", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/ui/broker/api/state") {
		t.Fatalf("unexpected proxy response: %d %s", rec.Code, rec.Body.String())
	}

	// 7. Path traversal blocked (ServeMux cleans raw .. -> 307; encoded %2e%2e -> 400)
	req = httptest.NewRequest("GET", "/ui/proxy/broker/../secret", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected non-200 on traversal, got %d", rec.Code)
	}
	req = httptest.NewRequest("GET", "/ui/proxy/broker/%2e%2e/secret", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on encoded traversal, got %d", rec.Code)
	}

	// 8. Logout requires CSRF and revokes session
	req = httptest.NewRequest("GET", "/ui/", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	// Extract CSRF token from hidden input
	body := rec.Body.String()
	marker := `name="csrf_token" value="`
	idx := strings.Index(body, marker)
	if idx < 0 {
		t.Fatalf("missing csrf_token in dashboard")
	}
	csrf := body[idx+len(marker):]
	csrf = csrf[:strings.Index(csrf, `"`)]

	req = httptest.NewRequest("POST", "/ui/logout", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 logout without CSRF, got %d", rec.Code)
	}

	req = httptest.NewRequest("POST", "/ui/logout", nil)
	req.AddCookie(sessCookie)
	req.Header.Set("X-CSRF-Token", csrf)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 on valid logout, got %d", rec.Code)
	}

	// Revoked session is rejected
	req = httptest.NewRequest("GET", "/ui/api/status", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rec.Code)
	}
}
