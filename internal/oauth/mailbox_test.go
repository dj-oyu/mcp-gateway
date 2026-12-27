package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	mbxBack     = "https://chat.example.com/cb"
	mbxVerifier = "mailbox-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
)

type mbxOAuth struct {
	t   *testing.T
	st  *store.Store
	box *mailbox.Service
	mux *http.ServeMux
	now time.Time

	back string // the client's redirect_uri
}

func newMbxOAuth(t *testing.T) *mbxOAuth {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &mbxOAuth{t: t, st: st, mux: http.NewServeMux(), now: time.Unix(10000, 0), back: mbxBack}
	clock := func() time.Time { return f.now }
	srv := oauth.NewServer(oauth.Config{
		IssuerURL: "https://sbc.ts.net", AllowedGoogleSub: "owner", Store: st, OIDC: &fakeOIDC{subject: "owner"}, Clock: clock,
		MailboxAgents: func() (out []oauth.MailboxAgent) {
			for _, p := range f.box.Peers() {
				out = append(out, oauth.MailboxAgent{Name: p.Name, Title: p.Title})
			}
			return out
		},
		NewMailboxAgent: &oauth.NewMailboxAgent{
			Suggest: func(client string) (string, string) { return f.box.SuggestAgent(client) },
			Add: func(ctx context.Context, name, title string) (string, error) {
				err := f.box.AddAgent(ctx, name, title)
				if why := mailbox.StartError(""); errors.As(err, &why) {
					return why.Error(), nil
				}
				return "", err
			},
		},
	})
	srv.RegisterRoutes(f.mux)
	f.mux.Handle("/mcp", srv.RequireBearer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})))
	f.box = mailbox.New(mailbox.Config{Store: st, Peers: []mailbox.Peer{{Name: "dots", Title: "OpenAI Dots"}, {Name: "grok"}}, Clock: clock})
	return f
}

func (f *mbxOAuth) do(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	return rec
}

func (f *mbxOAuth) post(path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return f.do(r)
}

// login goes to the page that asks the human.
func (f *mbxOAuth) login(path, client, resource string) (id string, page *httptest.ResponseRecorder) {
	f.t.Helper()
	q := url.Values{
		"response_type": {"code"}, "client_id": {client}, "redirect_uri": {f.back}, "state": {"st"},
		"code_challenge": {pkceS256(mbxVerifier)}, "code_challenge_method": {"S256"},
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	rec := f.do(httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil))
	if rec.Code != http.StatusFound {
		return "", rec
	}
	google, _ := url.Parse(rec.Header().Get("Location"))
	page = f.do(httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g&state="+url.QueryEscape(google.Query().Get("state")), nil))
	if m := regexp.MustCompile(`name="id" value="([^"]+)"`).FindStringSubmatch(page.Body.String()); m != nil {
		id = m[1]
	}
	return id, page
}

func (f *mbxOAuth) answer(id string, page *httptest.ResponseRecorder, answer, agent string) url.Values {
	f.t.Helper()
	rec := f.post("/oauth/consent", url.Values{"id": {id}, "answer": {answer}, "agent": {agent}}, page.Result().Cookies()...)
	u, err := url.Parse(strings.TrimPrefix(rec.Header().Get("Refresh"), "0;url="))
	// The page moves on by itself, or with a press. A redirect would be held to form-action.
	if err != nil || rec.Code != http.StatusOK || !strings.HasPrefix(u.String(), f.back) || u.Query().Get("state") != "st" ||
		!strings.Contains(rec.Body.String(), `href="`+html.EscapeString(u.String())+`"`) {
		f.t.Fatalf("%d %s %s", rec.Code, u, rec.Body)
	}
	return u.Query()
}

func (f *mbxOAuth) token(path string, form url.Values) (int, map[string]any) {
	rec := f.post(path, form)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (f *mbxOAuth) codeForm(client, code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "redirect_uri": {f.back}, "code_verifier": {mbxVerifier}}
}

// opens reports what a token opens.
func (f *mbxOAuth) opens(token any) (mcp bool, agent string) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token.(string))
	c, ok := f.box.Authenticate(r)
	if !ok {
		c.Agent = ""
	}
	return f.do(r).Code == http.StatusOK, c.Agent
}

func TestMailboxOAuth_DiscoveryKeepsTheTwoEntrancesApart(t *testing.T) {
	f := newMbxOAuth(t)
	get := func(path string) (m map[string]any) {
		rec := f.do(httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &m) != nil {
			t.Fatal(path, rec.Code, rec.Body)
		}
		return m
	}
	const base = "https://sbc.ts.net"
	if m := get("/.well-known/oauth-protected-resource/agents/mcp"); m["resource"] != base+"/agents/mcp" || m["authorization_servers"].([]any)[0] != base+"/agents" {
		t.Fatal(m)
	}
	if m := get("/.well-known/oauth-protected-resource/mcp"); m["resource"] != base+"/mcp" || m["authorization_servers"].([]any)[0] != base {
		t.Fatal(m)
	}
	for _, p := range []string{"/.well-known/oauth-authorization-server/agents", "/agents/.well-known/oauth-authorization-server"} {
		if m := get(p); m["issuer"] != base+"/agents" || m["token_endpoint"] != base+"/agents/token" || m["authorization_endpoint"] != base+"/agents/authorize" {
			t.Fatal(m)
		}
	}
	if m := get("/.well-known/oauth-authorization-server"); m["issuer"] != base || m["token_endpoint"] != base+"/token" {
		t.Fatal(m)
	}
	if oauth.MailboxChallenge(base+"/") != `Bearer resource_metadata="https://sbc.ts.net/.well-known/oauth-protected-resource/agents/mcp"` {
		t.Fatal(oauth.MailboxChallenge(base))
	}
}

func TestMailboxOAuth_TokenOpensOnlyTheMailbox(t *testing.T) {
	f := newMbxOAuth(t)
	for _, c := range []struct{ base, resource string }{
		{"/agents", ""}, {"/agents", "https://sbc.ts.net/agents/mcp"}, {"", "https://SBC.ts.net/agents/mcp/"},
	} {
		client := registerClient(t, f.mux, mbxBack)
		id, page := f.login(c.base+"/authorize", client, c.resource)
		if body := page.Body.String(); id == "" || !strings.Contains(body, "chat.example.com") || !strings.Contains(body, "gemini-cli") || strings.Contains(body, "required checked") {
			t.Fatal(body)
		}
		csp := page.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "form-action 'self';") || strings.Contains(csp, "unsafe") || page.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatal(csp)
		}
		code := f.answer(id, page, "allow", "dots").Get("code")
		status, tok := f.token(c.base+"/token", f.codeForm(client, code))
		if status != http.StatusOK {
			t.Fatal(tok)
		}
		if mcp, agent := f.opens(tok["access_token"]); mcp || agent != "dots" {
			t.Fatal(c, mcp, agent)
		}
		if status, _ := f.token("/token", f.codeForm(client, code)); status != http.StatusBadRequest {
			t.Fatal("a code works twice")
		}
	}
	// The way to /mcp stays as it was, and the entrance under /agents never leads there.
	client := registerClient(t, f.mux, mbxBack)
	if _, rec := f.login("/agents/authorize", client, "https://sbc.ts.net/mcp"); rec.Code != http.StatusBadRequest {
		t.Fatal(rec.Code)
	}
	_, rec := f.login("/authorize", client, "")
	u, _ := url.Parse(rec.Header().Get("Location"))
	_, tok := f.token("/token", f.codeForm(client, u.Query().Get("code")))
	if mcp, agent := f.opens(tok["access_token"]); !mcp || agent != "" {
		t.Fatal(mcp, agent)
	}
}

func TestMailboxOAuth_OnlyTheOwnersAnswerCounts(t *testing.T) {
	f := newMbxOAuth(t)
	client := registerClient(t, f.mux, mbxBack)
	ask := func() (string, *httptest.ResponseRecorder) { return f.login("/agents/authorize", client, "") }

	id, page := ask()
	if q := f.answer(id, page, "deny", "dots"); q.Get("error") != "access_denied" || q.Get("code") != "" {
		t.Fatal(q)
	}
	for _, agent := range []string{"", "claude", "nobody"} {
		id, page = ask()
		if q := f.answer(id, page, "allow", agent); q.Get("error") != "access_denied" {
			t.Fatal(agent, q)
		}
	}
	form := func(id string) url.Values { return url.Values{"id": {id}, "answer": {"allow"}, "agent": {"dots"}} }
	id, page = ask()
	_, other := ask()
	if rec := f.post("/oauth/consent", form(id)); rec.Code != http.StatusForbidden {
		t.Fatal("an answer without the cookie:", rec.Code)
	}
	if rec := f.post("/oauth/consent", form(id), other.Result().Cookies()...); rec.Code != http.StatusForbidden {
		t.Fatal("an answer from another browser:", rec.Code)
	}
	id, page = ask()
	f.now = f.now.Add(11 * time.Minute)
	if rec := f.post("/oauth/consent", form(id), page.Result().Cookies()...); rec.Code != http.StatusForbidden {
		t.Fatal("a late answer:", rec.Code)
	}
}

func TestMailboxOAuth_TokenChecksAndRevocation(t *testing.T) {
	f := newMbxOAuth(t)
	client := registerClient(t, f.mux, mbxBack)
	code := func() string {
		id, page := f.login("/agents/authorize", client, "")
		return f.answer(id, page, "allow", "dots").Get("code")
	}
	for name, value := range map[string]string{
		"code_verifier": strings.Repeat("x", 50), "client_id": "someone", "redirect_uri": "https://evil.example.com/cb", "resource": "https://sbc.ts.net/mcp",
	} {
		form := f.codeForm(client, code())
		form.Set(name, value)
		if status, out := f.token("/agents/token", form); status != http.StatusBadRequest {
			t.Fatal(name, out)
		}
	}
	late := f.codeForm(client, code())
	f.now = f.now.Add(6 * time.Minute)
	if status, _ := f.token("/agents/token", late); status != http.StatusBadRequest {
		t.Fatal("a late code works")
	}

	get := func() map[string]any {
		_, tok := f.token("/agents/token", f.codeForm(client, code()))
		return tok
	}
	refresh := func(tok any) (int, map[string]any) {
		return f.token("/agents/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.(string)}, "client_id": {client}})
	}
	first := get()
	f.now = f.now.Add(61 * time.Minute)
	if _, agent := f.opens(first["access_token"]); agent != "" {
		t.Fatal("an expired token works")
	}
	_, second := refresh(first["refresh_token"])
	if mcp, agent := f.opens(second["access_token"]); mcp || agent != "dots" {
		t.Fatal(mcp, agent, second)
	}
	if status, _ := refresh(first["refresh_token"]); status != http.StatusBadRequest {
		t.Fatal("a refresh token works twice")
	}
	if _, agent := f.opens(second["access_token"]); agent != "" {
		t.Fatal("a copied refresh token must end the connection")
	}

	tok := get()
	if rec := f.post("/agents/revoke", url.Values{"token": {tok["refresh_token"].(string)}}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	if _, agent := f.opens(tok["access_token"]); agent != "" {
		t.Fatal("a revoked connection works")
	}
	tok = get()
	conns, err := f.box.Connections(context.Background())
	if err != nil || len(conns) != 1 || conns[0].ClientName != "gemini-cli" {
		t.Fatal(conns, err)
	}
	if err := f.box.RevokeConnection(context.Background(), conns[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, agent := f.opens(tok["access_token"]); agent != "" {
		t.Fatal("the human's cut has no effect")
	}
}

func TestMailboxOAuth_ASecondPressChangesNothing(t *testing.T) {
	f := newMbxOAuth(t)
	client := registerClient(t, f.mux, mbxBack)
	id, page := f.login("/agents/authorize", client, "")
	id2, page2 := f.login("/agents/authorize", client, "") // a second page in the same browser
	both := append(page.Result().Cookies(), page2.Result().Cookies()...)
	press := func(id, answer, agent string) *httptest.ResponseRecorder {
		return f.post("/oauth/consent", url.Values{"id": {id}, "answer": {answer}, "agent": {agent}}, both...)
	}
	first := press(id, "allow", "dots").Header().Get("Refresh")
	if again := press(id, "deny", "grok").Header().Get("Refresh"); first == "" || again != first {
		t.Fatal("the first answer does not stand:", first, again)
	}
	if rec := press(id2, "allow", "grok"); rec.Header().Get("Refresh") == "" {
		t.Fatal("the other page:", rec.Code, rec.Body)
	}
	back, _ := url.Parse(strings.TrimPrefix(first, "0;url="))
	status, tok := f.token("/agents/token", f.codeForm(client, back.Query().Get("code")))
	if status != http.StatusOK {
		t.Fatal(tok)
	}
	if _, agent := f.opens(tok["access_token"]); agent != "dots" {
		t.Fatal(agent)
	}
	if rec := press(id, "allow", "dots"); rec.Code != http.StatusOK || rec.Header().Get("Refresh") != "" || strings.Contains(rec.Body.String(), "mbc_") {
		t.Fatal("a press after the client took the code:", rec.Code, rec.Header())
	}
	f.now = f.now.Add(6 * time.Minute)
	if rec := press(id, "allow", "dots"); rec.Code != http.StatusForbidden {
		t.Fatal("a press after the code ran out:", rec.Code)
	}
}

// An app that nobody registered before gets a name on the page itself.
func TestMailboxOAuth_TheHumanAddsAnAgent(t *testing.T) {
	f := newMbxOAuth(t)
	client := registerClient(t, f.mux, mbxBack) // calls itself gemini-cli
	id, page := f.login("/agents/authorize", client, "")
	if body := page.Body.String(); !strings.Contains(body, `value=":new"`) || !strings.Contains(body, `name="new_name" value="gemini-cli"`) || len(f.box.Peers()) != 2 {
		t.Fatal(body)
	}
	press := func(id string, page *httptest.ResponseRecorder, answer, name, title string) *httptest.ResponseRecorder {
		return f.post("/oauth/consent", url.Values{"id": {id}, "answer": {answer}, "agent": {":new"}, "new_name": {name}, "new_title": {title}}, page.Result().Cookies()...)
	}
	// A name that cannot be used comes back with the reason, and the question stays open.
	for name, why := range map[string]string{"dots": "もう使われています", "Bad Name": "名前は英小文字で", "claude": "名前は英小文字で", "": "名前は英小文字で", `"><script>`: "名前は英小文字で"} {
		rec := press(id, page, "allow", name, "<b>表示名")
		body := rec.Body.String()
		if rec.Code != http.StatusOK || rec.Header().Get("Refresh") != "" || !strings.Contains(body, why) || !strings.Contains(body, `name="id" value="`+id+`"`) ||
			!strings.Contains(body, `name="new_name" value="`+html.EscapeString(name)+`"`) && name != `"><script>` || strings.Contains(body, "<script>") || strings.Contains(body, "<b>") || !strings.Contains(body, `value=":new" required checked`) {
			t.Fatalf("%q = %d %s", name, rec.Code, body)
		}
	}
	// Without the cookie of that page nothing is added, and neither with "deny".
	if rec := f.post("/oauth/consent", url.Values{"id": {id}, "answer": {"allow"}, "agent": {":new"}, "new_name": {"forged"}}); rec.Code != http.StatusForbidden {
		t.Fatal(rec.Code)
	}
	id2, page2 := f.login("/agents/authorize", client, "")
	if rec := press(id2, page2, "deny", "denied", ""); !strings.Contains(rec.Header().Get("Refresh"), "access_denied") {
		t.Fatal(rec.Header())
	}
	if len(f.box.Peers()) != 2 {
		t.Fatal(f.box.Peers())
	}

	first := press(id, page, "allow", " gemini ", "Gemini")
	again := press(id, page, "allow", "other", "")
	if r := first.Header().Get("Refresh"); r == "" || again.Header().Get("Refresh") != r {
		t.Fatal(first.Code, first.Body, again.Body)
	}
	if p := f.box.Peers(); len(p) != 3 || p[2].Name != "gemini" || p[2].Title != "Gemini" {
		t.Fatal(p)
	}
	back, _ := url.Parse(strings.TrimPrefix(first.Header().Get("Refresh"), "0;url="))
	status, tok := f.token("/agents/token", f.codeForm(client, back.Query().Get("code")))
	if status != http.StatusOK {
		t.Fatal(tok)
	}
	if mcp, agent := f.opens(tok["access_token"]); mcp || agent != "gemini" {
		t.Fatal(mcp, agent)
	}
	// Removed, its token opens nothing, also after someone else gets the name.
	for _, change := range []func() error{
		func() error { return f.box.RemoveAgent(context.Background(), "gemini") },
		func() error { return f.box.AddAgent(context.Background(), "gemini", "") },
	} {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		if _, agent := f.opens(tok["access_token"]); agent != "" {
			t.Fatal("still open for", agent)
		}
	}
}

func TestMailboxOAuth_TheHumanGetsPages(t *testing.T) {
	f := newMbxOAuth(t)
	client := registerClient(t, f.mux, mbxBack)
	id, page := f.login("/agents/authorize", client, "")
	c := page.Result().Cookies()
	if len(c) != 1 || !c[0].HttpOnly || !c[0].Secure || c[0].SameSite != http.SameSiteNoneMode || c[0].Path != "/oauth/consent" {
		t.Fatal(c)
	}
	noCookie := f.post("/oauth/consent", url.Values{"id": {id}, "answer": {"allow"}, "agent": {"dots"}})
	unknown := f.post("/oauth/consent", url.Values{"id": {"x"}, "answer": {"allow"}, "agent": {"dots"}}, c...)
	late := f.do(httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g&state=used", nil))
	for _, rec := range []*httptest.ResponseRecorder{noCookie, unknown, late} {
		if rec.Code < 400 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(rec.Body.String(), "最初から始めてください") ||
			rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Refresh") != "" {
			t.Fatal(rec.Code, rec.Header(), rec.Body)
		}
	}
	if q := f.answer(id, page, "allow", "dots"); q.Get("code") == "" {
		t.Fatal("a refused answer used the question up")
	}
}

// Gemini's custom apps, as others have logged them: six addresses of Google's account linking, a
// request for a client secret, and one refresh token that is used over and over.
func TestMailboxOAuth_GeminiConnectsAndStaysConnected(t *testing.T) {
	const own = "user_bound_custom-mcp-123-sbc_ts_net"
	var backs []string
	for _, host := range []string{"oauth-redirect", "oauth-redirect-sandbox", "oauth-redirect-test"} {
		for _, way := range []string{"r", "a"} {
			backs = append(backs, "https://"+host+".googleusercontent.com/"+way+"/"+own)
		}
	}
	for _, method := range []string{"client_secret_post", "client_secret_basic"} {
		f := newMbxOAuth(t)
		f.back = backs[0]
		register := func(backs []string) string {
			body, _ := json.Marshal(map[string]any{
				"client_name": "Google", "redirect_uris": backs, "token_endpoint_auth_method": method,
				"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			})
			rec := f.do(httptest.NewRequest(http.MethodPost, "/agents/register", strings.NewReader(string(body))))
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusCreated || out["token_endpoint_auth_method"] != "none" || out["client_secret"] != nil {
				t.Fatal(method, rec.Code, rec.Body)
			}
			return out["client_id"].(string)
		}
		// token sends the client's name the way that method says. There is no secret to go with it.
		token := func(client string, form url.Values) (int, map[string]any) {
			form.Del("client_id")
			r := httptest.NewRequest(http.MethodPost, "/agents/token", nil)
			if method == "client_secret_basic" {
				r.SetBasicAuth(url.QueryEscape(client), "")
			} else {
				form.Set("client_id", client)
				form.Set("client_secret", "")
			}
			r.Body = io.NopCloser(strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := f.do(r)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			return rec.Code, out
		}
		connect := func(client string) map[string]any {
			id, page := f.login("/agents/authorize", client, "https://sbc.ts.net/agents/mcp")
			status, tok := token(client, f.codeForm(client, f.answer(id, page, "allow", "grok").Get("code")))
			if status != http.StatusOK {
				t.Fatal(method, tok)
			}
			return tok
		}
		renew := func(client string, refresh any) (int, map[string]any) {
			return token(client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh.(string)}})
		}

		client := register(backs)
		first := connect(client)
		for day := range 60 { // twice as long as a refresh token lives without being used
			f.now = f.now.Add(24 * time.Hour)
			status, tok := renew(client, first["refresh_token"])
			if status != http.StatusOK || tok["refresh_token"] != first["refresh_token"] {
				t.Fatal(method, day, status, tok)
			}
			if mcp, agent := f.opens(tok["access_token"]); mcp || agent != "grok" {
				t.Fatal(method, day, mcp, agent)
			}
		}
		if status, _ := renew(register(backs), first["refresh_token"]); status != http.StatusBadRequest {
			t.Fatal("another client used the token")
		}
		f.now = f.now.Add(31 * 24 * time.Hour)
		if status, _ := renew(client, first["refresh_token"]); status != http.StatusBadRequest {
			t.Fatal("a token that nobody used for a month still works")
		}
		cut := connect(client)
		if rec := f.post("/agents/revoke", url.Values{"token": {cut["refresh_token"].(string)}}); rec.Code != http.StatusOK {
			t.Fatal(rec.Code)
		}
		if status, _ := renew(client, cut["refresh_token"]); status != http.StatusBadRequest {
			t.Fatal("a cut connection came back")
		}

		// One address elsewhere, and it is not Google's account linking any more.
		mixed := register(append([]string{"https://evil.example.com/r/" + own}, backs...))
		tok := connect(mixed)
		if status, next := renew(mixed, tok["refresh_token"]); status != http.StatusOK || next["refresh_token"] == tok["refresh_token"] {
			t.Fatal(status, next)
		}
		if status, _ := renew(mixed, tok["refresh_token"]); status != http.StatusBadRequest {
			t.Fatal("a refresh token works twice")
		}
	}

	f := newMbxOAuth(t)
	body := `{"redirect_uris":["` + backs[0] + `"],"token_endpoint_auth_method":"private_key_jwt"}`
	if rec := f.do(httptest.NewRequest(http.MethodPost, "/agents/register", strings.NewReader(body))); rec.Code != http.StatusBadRequest {
		t.Fatal(rec.Code)
	}
}
