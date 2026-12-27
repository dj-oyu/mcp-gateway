package oauth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

type fakeOIDC struct {
	subject string
	err     error
}

func (f *fakeOIDC) AuthCodeURL(state, nonce string) string {
	return "https://accounts.google.com/o/oauth2/v2/auth?state=" + url.QueryEscape(state) + "&nonce=" + url.QueryEscape(nonce)
}

func (f *fakeOIDC) ExchangeAndVerify(_ context.Context, _ string, expectedNonce string) (oauth.OIDCIdentity, error) {
	if f.err != nil {
		return oauth.OIDCIdentity{}, f.err
	}
	return oauth.OIDCIdentity{Subject: f.subject, Nonce: expectedNonce}, nil
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func newTestOAuthServer(t *testing.T, oidc oauth.OIDCProvider) (*oauth.Server, *http.ServeMux, *time.Time) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Unix(10000, 0)
	srv := oauth.NewServer(oauth.Config{
		IssuerURL:        "https://sbc.ts.net",
		AllowedGoogleSub: "google-sub-owner",
		Store:            st,
		OIDC:             oidc,
		Clock:            func() time.Time { return now },
	})
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	mux.Handle("/mcp", srv.RequireBearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + oauth.SubjectFromContext(r.Context())))
	})))
	return srv, mux, &now
}

func registerClient(t *testing.T, mux http.Handler, redirectURI string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"client_name":                "gemini-cli",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /register status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode register resp: %v", err)
	}
	if resp.ClientID == "" {
		t.Fatal("empty client_id")
	}
	return resp.ClientID
}

func TestOAuth_WellKnownMetadata(t *testing.T) {
	_, mux, _ := newTestOAuthServer(t, &fakeOIDC{subject: "google-sub-owner"})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("protected-resource status=%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"https://sbc.ts.net/mcp"`) {
		t.Fatalf("unexpected protected resource metadata: %s", rec.Body.String())
	}

	// RFC 9728 path-scoped discovery URL used by Claude.ai / MCP clients
	recScoped := httptest.NewRecorder()
	mux.ServeHTTP(recScoped, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	if recScoped.Code != http.StatusOK || !strings.Contains(recScoped.Body.String(), `"https://sbc.ts.net/mcp"`) {
		t.Fatalf("path-scoped protected-resource failed: status=%d body=%s", recScoped.Code, recScoped.Body.String())
	}

	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("authorization-server status=%d", rec2.Code)
	}
	if !strings.Contains(rec2.Body.String(), `"S256"`) {
		t.Fatalf("expected S256 in metadata: %s", rec2.Body.String())
	}
}

func TestOAuth_PKCEEnforcedAndSingleAllowedSubject(t *testing.T) {
	oidc := &fakeOIDC{subject: "google-sub-attacker"}
	_, mux, _ := newTestOAuthServer(t, oidc)
	clientID := registerClient(t, mux, "http://127.0.0.1:4321/cb")

	// Reject non-S256 code_challenge_method
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"http://127.0.0.1:4321/cb"},
		"code_challenge":        {"plain-challenge-12345678901234567890123456789012345"},
		"code_challenge_method": {"plain"},
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/authorize?"+q.Encode(), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for plain PKCE, got %d", rec.Code)
	}

	// Valid /authorize redirects to Google OIDC
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGH"
	q.Set("code_challenge", pkceS256(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", "cli-state-1")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/authorize?"+q.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 from /authorize, got %d body=%s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	internalState := loc.Query().Get("state")

	// Google callback with unallowed sub -> error=access_denied (INV: onlyAllowedSubjectHasTokens)
	cbRec := httptest.NewRecorder()
	mux.ServeHTTP(cbRec, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g-code&state="+url.QueryEscape(internalState), nil))
	if cbRec.Code != http.StatusFound {
		t.Fatalf("expected 302 on access_denied, got %d", cbRec.Code)
	}
	cbLoc, _ := url.Parse(cbRec.Header().Get("Location"))
	if cbLoc.Query().Get("error") != "access_denied" || cbLoc.Query().Get("code") != "" {
		t.Fatalf("expected access_denied without code, got %s", cbLoc.String())
	}
}

func TestOAuth_FullFlowRotationReuseDetectionAndBearer(t *testing.T) {
	oidc := &fakeOIDC{subject: "google-sub-owner"}
	_, mux, now := newTestOAuthServer(t, oidc)
	clientID := registerClient(t, mux, "http://127.0.0.1:4321/cb")

	// Unauthenticated /mcp -> 401 with WWW-Authenticate
	unauth := httptest.NewRecorder()
	mux.ServeHTTP(unauth, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if unauth.Code != http.StatusUnauthorized || !strings.Contains(unauth.Header().Get("WWW-Authenticate"), "oauth-protected-resource") {
		t.Fatalf("expected 401 with resource_metadata, got %d hdr=%q", unauth.Code, unauth.Header().Get("WWW-Authenticate"))
	}

	// 1. /authorize
	verifier := "super-secret-pkce-verifier-value-0123456789abcdef"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"http://127.0.0.1:4321/cb"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {"cli-state-ok"},
	}
	authRec := httptest.NewRecorder()
	mux.ServeHTTP(authRec, httptest.NewRequest(http.MethodGet, "/authorize?"+q.Encode(), nil))
	loc, _ := url.Parse(authRec.Header().Get("Location"))
	internalState := loc.Query().Get("state")

	// 2. /oauth/google/callback -> issues auth code
	cbRec := httptest.NewRecorder()
	mux.ServeHTTP(cbRec, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g-code&state="+url.QueryEscape(internalState), nil))
	cbLoc, _ := url.Parse(cbRec.Header().Get("Location"))
	authCode := cbLoc.Query().Get("code")
	if authCode == "" || cbLoc.Query().Get("state") != "cli-state-ok" {
		t.Fatalf("unexpected callback redirect: %s", cbLoc.String())
	}

	// 3. /token with WRONG PKCE verifier -> must fail (400)
	badForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"redirect_uri":  {"http://127.0.0.1:4321/cb"},
		"client_id":     {clientID},
		"code_verifier": {"wrong-verifier-value-0123456789abcdef"},
	}
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for wrong PKCE verifier, got %d", badRec.Code)
	}

	// 4. Re-authorize & exchange with CORRECT verifier
	authRec2 := httptest.NewRecorder()
	mux.ServeHTTP(authRec2, httptest.NewRequest(http.MethodGet, "/authorize?"+q.Encode(), nil))
	loc2, _ := url.Parse(authRec2.Header().Get("Location"))
	cbRec2 := httptest.NewRecorder()
	mux.ServeHTTP(cbRec2, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g-code&state="+url.QueryEscape(loc2.Query().Get("state")), nil))
	cbLoc2, _ := url.Parse(cbRec2.Header().Get("Location"))
	authCode2 := cbLoc2.Query().Get("code")

	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode2},
		"redirect_uri":  {"http://127.0.0.1:4321/cb"},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	}
	tokRec := httptest.NewRecorder()
	tokReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(tokenForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("POST /token status=%d body=%s", tokRec.Code, tokRec.Body.String())
	}
	var tok1 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	_ = json.Unmarshal(tokRec.Body.Bytes(), &tok1)
	if tok1.AccessToken == "" || tok1.RefreshToken == "" || tok1.TokenType != "Bearer" {
		t.Fatalf("unexpected token response: %+v", tok1)
	}

	// 5. Access /mcp with Bearer token -> 200 OK
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	mcpReq.Header.Set("Authorization", "Bearer "+tok1.AccessToken)
	mcpRec := httptest.NewRecorder()
	mux.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK || mcpRec.Body.String() != "ok:google-sub-owner" {
		t.Fatalf("expected 200 ok:google-sub-owner, got %d %q", mcpRec.Code, mcpRec.Body.String())
	}

	// 6. Rotate refresh token
	*now = now.Add(10 * time.Minute)
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok1.RefreshToken},
		"client_id":     {clientID},
	}
	refRec := httptest.NewRecorder()
	refReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("refresh rotate status=%d body=%s", refRec.Code, refRec.Body.String())
	}
	var tok2 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(refRec.Body.Bytes(), &tok2)

	// 7. Replay old refresh token (tok1.RefreshToken) -> Reuse Detection revokes entire family!
	replayRec := httptest.NewRecorder()
	replayReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(refForm.Encode()))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on refresh token reuse, got %d", replayRec.Code)
	}

	// Both tok1.AccessToken and tok2.AccessToken must now fail with 401!
	for name, at := range map[string]string{"tok1": tok1.AccessToken, "tok2": tok2.AccessToken} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+at)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s after reuse detection, got %d", name, w.Code)
		}
	}
}

func TestOAuth_OIDCErrorReturnsAccessDenied(t *testing.T) {
	oidc := &fakeOIDC{err: errors.New("invalid id token signature")}
	_, mux, _ := newTestOAuthServer(t, oidc)
	clientID := registerClient(t, mux, "http://127.0.0.1:4321/cb")

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"http://127.0.0.1:4321/cb"},
		"code_challenge":        {pkceS256("verifier-012345678901234567890123456789012345")},
		"code_challenge_method": {"S256"},
	}
	authRec := httptest.NewRecorder()
	mux.ServeHTTP(authRec, httptest.NewRequest(http.MethodGet, "/authorize?"+q.Encode(), nil))
	loc, _ := url.Parse(authRec.Header().Get("Location"))

	cbRec := httptest.NewRecorder()
	mux.ServeHTTP(cbRec, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=bad&state="+url.QueryEscape(loc.Query().Get("state")), nil))
	if cbRec.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect with error, got %d", cbRec.Code)
	}
	cbLoc, _ := url.Parse(cbRec.Header().Get("Location"))
	if cbLoc.Query().Get("error") != "access_denied" {
		t.Fatalf("expected error=access_denied, got %s", cbLoc.String())
	}
}

// Gemini goes on using its first refresh token. Everyone else still gets a new one each time.
func TestOAuth_GoogleAccountLinkingStaysConnected(t *testing.T) {
	_, mux, now := newTestOAuthServer(t, &fakeOIDC{subject: "google-sub-owner"})
	const back, verifier = "https://oauth-redirect.googleusercontent.com/r/project", "super-secret-pkce-verifier-value-0123456789abcdef"
	client := registerClient(t, mux, back)
	do := func(req *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	token := func(form url.Values) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := do(req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err, rec.Body)
		}
		return rec.Code, out
	}
	mcp := func(access any) int {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+access.(string))
		return do(req).Code
	}

	q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {back}, "code_challenge": {pkceS256(verifier)}, "code_challenge_method": {"S256"}, "state": {"s"}}
	loc, _ := url.Parse(do(httptest.NewRequest(http.MethodGet, "/authorize?"+q.Encode(), nil)).Header().Get("Location"))
	loc, _ = url.Parse(do(httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g&state="+url.QueryEscape(loc.Query().Get("state")), nil)).Header().Get("Location"))
	status, first := token(url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {back}, "client_id": {client}, "code_verifier": {verifier}})
	if status != http.StatusOK {
		t.Fatal(status, first)
	}
	refresh := first["refresh_token"].(string)
	renew := func(client string) (int, map[string]any) {
		return token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	}
	for day := range 60 { // twice as long as a refresh token lives without being used
		*now = now.Add(24 * time.Hour)
		status, tok := renew(client)
		if status != http.StatusOK || tok["refresh_token"] != refresh || mcp(tok["access_token"]) != http.StatusOK {
			t.Fatal(day, status, tok)
		}
	}
	if status, _ := renew(registerClient(t, mux, back)); status != http.StatusBadRequest {
		t.Fatal("another client used the token")
	}
	*now = now.Add(31 * 24 * time.Hour)
	if status, _ := renew(client); status != http.StatusBadRequest {
		t.Fatal("a token that nobody used for a month still works")
	}
}
