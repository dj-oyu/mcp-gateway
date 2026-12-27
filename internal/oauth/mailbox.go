package oauth

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// The OAuth entrance of docs/spec/08-agent-mailbox.md §3.3. It gives an outside agent a connection
// that opens /agents/mcp and nothing else. The human picks which agent the connection acts as; the
// name that the client gives itself decides nothing.

const (
	mailboxPath = "/agents/mcp"

	mailboxCodePrefix    = "mbc_"
	mailboxAccessPrefix  = "mgc_" // internal/mailbox looks for it
	mailboxRefreshPrefix = "mgr_"

	consentCookie = "mailbox_consent_" // and a part that differs per page, so that two open pages both work
	maxConsents   = 50
)

// MailboxAgent is an agent that a connection may act as.
type MailboxAgent struct{ Name, Title string }

// NewMailboxAgent adds an agent that the human names on the consent page. An app cannot do it: what
// it calls itself is only the suggestion in the form.
type NewMailboxAgent struct {
	Suggest func(client string) (name, title string)
	Add     func(ctx context.Context, name, title string) (problem string, err error) // problem is for the human
}

// mailboxGrant waits for the human's answer, and then for the client to fetch its tokens. It lives
// in RAM: after a restart the client asks again.
type mailboxGrant struct {
	req        store.AuthRequest
	clientName string
	agent      string
	expires    time.Time
	back, code string // once the human answered: where the browser goes, and the code it brings along
}

//go:embed consent.html
var consentHTML string

var consentTmpl = template.Must(template.New("consent").Parse(consentHTML))

// notice is a page that ends the human's part. Whoever sees it sits at a browser, so it is not the
// JSON that clients get.
type notice struct {
	Title, Text string
	Steps       []string
	Back, Host  string // where the browser goes on by itself, and with a press if it does not
	Nonce       string
}

var (
	noticeNoCookie = notice{
		Title: "許可を受け取れませんでした",
		Text:  "許可の画面を開いたブラウザの印（Cookie）が届きませんでした。この操作では、何もつながっていません。",
		Steps: []string{
			"この画面を閉じ、つなぎたいアプリに戻って、接続を最初から始めてください。",
			"また同じ表示になるときは、アプリの中の画面ではなく、Safari や Chrome で開いてください。Cookie を止める設定やシークレットモードも外してください。",
			"それでもつながらないときは、受信箱の「相手と設定」で鍵を発行し、アプリに登録してください。",
		},
	}
	noticeExpired = notice{
		Title: "この画面は期限が切れています",
		Text:  "許可の画面は 10 分で使えなくなります。gateway を入れ替えたときも使えなくなります。",
		Steps: []string{"この画面を閉じ、つなぎたいアプリに戻って、接続を最初から始めてください。"},
	}
	noticeUsed = notice{
		Title: "この許可は受け取り済みです",
		Text:  "アプリは接続用の番号を受け取りました。この画面は閉じて、アプリに戻ってください。",
	}
	noticeLogin = notice{
		Title: "このログインの続きは使えません",
		Text:  "一度使ったか、始めてから 10 分が過ぎています。",
		Steps: []string{"この画面を閉じ、つなぎたいアプリに戻って、接続を最初から始めてください。"},
	}
)

func writeNotice(w http.ResponseWriter, status int, n notice) {
	n.Nonce = rand.Text()
	setPageHeaders(w, n.Nonce, "'none'")
	if n.Back != "" {
		// Not a redirect: Chrome and Safari hold every redirect after a form to form-action, also those
		// that the client's own page adds, and then nothing happens on the screen.
		w.Header().Set("Refresh", "0;url="+n.Back)
	}
	w.WriteHeader(status)
	_ = consentTmpl.ExecuteTemplate(w, "notice", n)
}

func setPageHeaders(w http.ResponseWriter, nonce, formAction string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", fmt.Sprintf(
		"default-src 'none'; style-src 'nonce-%s'; form-action %s; base-uri 'none'; frame-ancestors 'none'", nonce, formAction))
}

func (s *Server) registerMailboxRoutes(mux *http.ServeMux) {
	if s.mailboxAgents == nil {
		return
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource"+mailboxPath, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":                 s.issuer + mailboxPath,
			"resource_name":            "mcp-gateway mailbox",
			"authorization_servers":    []string{s.issuer + "/agents"},
			"bearer_methods_supported": []string{"header"},
		})
	})
	// An authorization server of its own: a client that leaves out the resource, as some do, must
	// not end up with a token for /mcp.
	for _, p := range []string{"/.well-known/oauth-authorization-server/agents", "/agents/.well-known/oauth-authorization-server"} {
		mux.HandleFunc("GET "+p, func(w http.ResponseWriter, _ *http.Request) { s.writeAuthServerMetadata(w, s.issuer+"/agents") })
	}
	mux.HandleFunc("GET /agents/authorize", func(w http.ResponseWriter, r *http.Request) { s.authorize(w, r, true) })
	mux.HandleFunc("POST /agents/register", s.handleRegister)
	mux.HandleFunc("POST /agents/token", s.handleToken)
	mux.HandleFunc("POST /agents/revoke", s.handleRevoke)
	mux.HandleFunc("POST /oauth/consent", s.handleConsent)
}

// MailboxChallenge is the WWW-Authenticate value that leads a client from /agents/mcp to here.
func MailboxChallenge(issuer string) string {
	return fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource%s"`, strings.TrimRight(issuer, "/"), mailboxPath)
}

func (s *Server) isMailboxResource(resource string) bool {
	return resource != "" && s.mailboxAgents != nil && canonicalResource(resource) == canonicalResource(s.issuer+mailboxPath)
}

// putGrant drops what ran out, and refuses when too many wait.
func (s *Server) putGrant(m map[string]mailboxGrant, id string, g mailboxGrant) bool {
	s.mailboxMu.Lock()
	defer s.mailboxMu.Unlock()
	return s.putGrantLocked(m, id, g)
}

func (s *Server) putGrantLocked(m map[string]mailboxGrant, id string, g mailboxGrant) bool {
	now := s.now()
	for k, v := range m {
		if !now.Before(v.expires) {
			delete(m, k)
		}
	}
	if len(m) >= maxConsents {
		return false
	}
	m[id] = g
	return true
}

// takeGrant returns a grant once.
func (s *Server) takeGrant(m map[string]mailboxGrant, id string) (mailboxGrant, bool) {
	s.mailboxMu.Lock()
	defer s.mailboxMu.Unlock()
	g, ok := m[id]
	delete(m, id)
	return g, ok && s.now().Before(g.expires)
}

// askConsent runs after Google confirmed that the human is the owner.
func (s *Server) askConsent(w http.ResponseWriter, r *http.Request, req store.AuthRequest) {
	client, err := s.store.GetClient(r.Context(), req.ClientID)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "unknown client")
		return
	}
	// The cookie ties the answer to this browser. It is the only place that holds the other half.
	id, secret := rand.Text(), rand.Text()
	if !s.putGrant(s.consents, hashToken(id+secret), mailboxGrant{req: req, clientName: client.ClientName, expires: s.now().Add(authRequestTTL)}) {
		redirectError(w, r, req.RedirectURI, "temporarily_unavailable", req.ClientState)
		return
	}
	cookie := &http.Cookie{
		Name: consentCookieName(id), Value: secret, Path: "/oauth/consent", MaxAge: int(authRequestTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
	if strings.HasPrefix(s.issuer, "https://") {
		// The page's own form counts as cross-site where an app opens the page in a sandboxed window.
		// A forged form gains nothing from None: it lacks the id, which only this page holds.
		cookie.Secure, cookie.SameSite = true, http.SameSiteNoneMode
	}
	http.SetCookie(w, cookie)
	q := consentQuestion{ID: id, Client: client.ClientName, Host: hostOf(req.RedirectURI)}
	if s.newMailboxAgent != nil {
		q.Name, q.Title = s.newMailboxAgent.Suggest(client.ClientName)
	}
	s.writeConsent(w, http.StatusOK, q)
}

// newAgent is the choice on the consent page that adds an agent. No agent can have this name.
const newAgent = ":new"

// consentQuestion is what the page shows. After a name that cannot be used, it comes again with the
// reason and with what the human entered.
type consentQuestion struct {
	ID, Client, Host string
	Name, Title      string // of the new agent
	Problem          string
}

func (s *Server) writeConsent(w http.ResponseWriter, status int, q consentQuestion) {
	nonce := rand.Text()
	setPageHeaders(w, nonce, "'self'")
	w.WriteHeader(status)
	_ = consentTmpl.Execute(w, struct {
		consentQuestion
		Nonce  string
		Agents []MailboxAgent
		New    string
	}{q, nonce, s.mailboxAgents(), map[bool]string{true: newAgent}[s.newMailboxAgent != nil]})
}

func hostOf(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Host
}

func consentCookieName(id string) string { return consentCookie + hashToken(id)[:16] }

func (s *Server) handleConsent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	id := r.PostFormValue("id")
	cookie, err := r.Cookie(consentCookieName(id))
	if err != nil {
		// What the browser says about the request is the only trace of why the cookie stayed behind.
		log.Printf("mailbox consent: no cookie (sec-fetch-site=%.20q dest=%.20q other_cookies=%d)", r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Sec-Fetch-Dest"), len(r.Cookies()))
		writeNotice(w, http.StatusForbidden, noticeNoCookie)
		return
	}
	key, allow, agent := hashToken(id+cookie.Value), r.PostFormValue("answer") == "allow", r.PostFormValue("agent")
	if allow && agent == newAgent && s.newMailboxAgent != nil {
		s.adding.Lock()
		defer s.adding.Unlock()
		if g, open := s.openConsent(key); open {
			agent = strings.TrimSpace(r.PostFormValue("new_name"))
			title := strings.TrimSpace(r.PostFormValue("new_title"))
			problem, err := s.newMailboxAgent.Add(r.Context(), agent, title)
			if err != nil {
				log.Printf("mailbox consent: add agent: %v", err)
				problem = "登録できませんでした。もう一度押してください"
			}
			if problem != "" {
				s.writeConsent(w, http.StatusOK, consentQuestion{ID: id, Client: g.clientName, Host: hostOf(g.req.RedirectURI), Name: agent, Title: title, Problem: problem})
				return
			}
		}
	}
	g, used, ok := s.answerConsent(key, allow, agent)
	switch {
	case !ok:
		writeNotice(w, http.StatusForbidden, noticeExpired)
	case used:
		writeNotice(w, http.StatusOK, noticeUsed)
	default:
		n := notice{Title: "許可しました", Text: "アプリに戻ります。まだ終わっていないので、画面が変わらないときは下を押してください。", Back: g.back}
		if g.code == "" {
			n.Title, n.Text = "つなぎませんでした", "アプリに戻ります。画面が変わらないときは下を押してください。"
		}
		n.Host = hostOf(g.back)
		log.Printf("mailbox consent: answered (allowed=%t agent=%q back=%q)", g.code != "", g.agent, n.Host)
		writeNotice(w, http.StatusOK, n)
	}
}

// openConsent returns a question that waits for its answer.
func (s *Server) openConsent(key string) (mailboxGrant, bool) {
	s.mailboxMu.Lock()
	defer s.mailboxMu.Unlock()
	g, ok := s.consents[key]
	return g, ok && g.back == "" && s.now().Before(g.expires)
}

// answerConsent settles a question. The first answer stands: a second press of the button leads to
// the same place, because the first response may never have reached the screen. used reports that the
// client already fetched its tokens.
func (s *Server) answerConsent(key string, allow bool, agent string) (g mailboxGrant, used, ok bool) {
	allow = allow && s.isMailboxAgent(agent)
	s.mailboxMu.Lock()
	defer s.mailboxMu.Unlock()
	g, ok = s.consents[key]
	if !ok || !s.now().Before(g.expires) {
		return g, false, false
	}
	if g.back != "" {
		_, waits := s.mailboxCodes[g.code]
		return g, g.code != "" && !waits, true
	}
	g.back = errorURL(g.req.RedirectURI, "access_denied", g.req.ClientState)
	if allow {
		c := g
		c.agent, c.expires = agent, s.now().Add(authCodeTTL)
		if code := mailboxCodePrefix + rand.Text(); s.putGrantLocked(s.mailboxCodes, code, c) {
			g.agent, g.code, g.back = agent, code, codeURL(g.req.RedirectURI, code, g.req.ClientState)
		} else {
			g.back = errorURL(g.req.RedirectURI, "temporarily_unavailable", g.req.ClientState)
		}
	}
	g.expires = s.now().Add(authCodeTTL) // a repeat makes sense only as long as the code
	s.consents[key] = g
	return g, false, true
}

func (s *Server) isMailboxAgent(name string) bool {
	for _, a := range s.mailboxAgents() {
		if a.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) handleMailboxCodeGrant(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	g, ok := s.takeGrant(s.mailboxCodes, f.Get("code"))
	refuse := func(code, why string) {
		log.Printf("mailbox token: refused %q: %s", g.agent, why)
		writeOAuthError(w, http.StatusBadRequest, code, why)
	}
	switch {
	case !ok:
		refuse("invalid_grant", "invalid, used, or expired authorization code")
		return
	case g.req.ClientID != f.Get("client_id") || g.req.RedirectURI != f.Get("redirect_uri"):
		refuse("invalid_grant", "client_id or redirect_uri mismatch")
		return
	case !verifyPKCES256(f.Get("code_verifier"), g.req.CodeChallenge):
		refuse("invalid_grant", "PKCE verification failed")
		return
	case f.Get("resource") != "" && !s.isMailboxResource(f.Get("resource")):
		refuse("invalid_target", "invalid resource indicator")
		return
	}
	s.writeMailboxTokens(w, "", func(t store.MailboxTokens) error {
		return s.store.CreateMailboxConnection(r.Context(), store.MailboxConnection{
			ID: rand.Text(), Agent: g.agent, ClientID: g.req.ClientID, ClientName: g.clientName, CreatedAt: s.now(),
		}, t)
	})
}

func (s *Server) handleMailboxRefresh(w http.ResponseWriter, r *http.Request) {
	old, keep := r.PostForm.Get("refresh_token"), ""
	if c, err := s.store.GetClient(r.Context(), r.PostForm.Get("client_id")); err == nil && keepsRefreshToken(c.RedirectURIs) {
		keep = old
	}
	s.writeMailboxTokens(w, keep, func(t store.MailboxTokens) error {
		return s.store.RotateMailboxConnection(r.Context(), hashToken(old), r.PostForm.Get("client_id"), s.now(), t)
	})
}

// keepsRefreshToken reports whether a client is Google's account linking, through which Gemini
// connects. It goes on using the first refresh token and asks servers not to replace it, so a second
// use is no sign of a copy there. The addresses cannot be borrowed: only Google gets the codes.
func keepsRefreshToken(redirectURIs []string) bool {
	for _, raw := range redirectURIs {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" {
			return false
		}
		switch u.Host {
		case "oauth-redirect.googleusercontent.com", "oauth-redirect-sandbox.googleusercontent.com", "oauth-redirect-test.googleusercontent.com":
		default:
			return false
		}
	}
	return len(redirectURIs) > 0
}

// writeMailboxTokens answers with new tokens. With keep, the refresh token stays the same one.
func (s *Server) writeMailboxTokens(w http.ResponseWriter, keep string, save func(store.MailboxTokens) error) {
	access, refresh, now := mailboxAccessPrefix+rand.Text()+rand.Text(), cmp.Or(keep, mailboxRefreshPrefix+rand.Text()+rand.Text()), s.now()
	err := save(store.MailboxTokens{
		Access: hashToken(access), AccessExpires: now.Add(accessTokenTTL),
		Refresh: hashToken(refresh), RefreshExpires: now.Add(refreshTokenTTL),
	})
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrExpired), errors.Is(err, store.ErrClientMatch), errors.Is(err, store.ErrTokenReuse):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token rejected")
		return
	case err != nil:
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist tokens")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": int(accessTokenTTL.Seconds()),
	})
}
