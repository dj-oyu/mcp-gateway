package oauth

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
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

	consentCookie = "mailbox_consent"
	maxConsents   = 50
)

// MailboxAgent is an agent that a connection may act as.
type MailboxAgent struct{ Name, Title string }

// mailboxGrant waits for the human's answer, and then for the client to fetch its tokens. It lives
// in RAM: after a restart the client asks again.
type mailboxGrant struct {
	req        store.AuthRequest
	clientName string
	agent      string
	expires    time.Time
}

//go:embed consent.html
var consentHTML string

var consentTmpl = template.Must(template.New("consent").Parse(consentHTML))

func (s *Server) registerMailboxRoutes(mux *http.ServeMux) {
	if len(s.mailboxAgents) == 0 {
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
	return resource != "" && len(s.mailboxAgents) > 0 && canonicalResource(resource) == canonicalResource(s.issuer+mailboxPath)
}

// putGrant drops what ran out, and refuses when too many wait.
func (s *Server) putGrant(m map[string]mailboxGrant, id string, g mailboxGrant) bool {
	s.mailboxMu.Lock()
	defer s.mailboxMu.Unlock()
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
	http.SetCookie(w, &http.Cookie{
		Name: consentCookie, Value: secret, Path: "/oauth/consent", MaxAge: int(authRequestTTL.Seconds()),
		HttpOnly: true, Secure: strings.HasPrefix(s.issuer, "https://"), SameSite: http.SameSiteStrictMode,
	})
	back, _ := url.Parse(req.RedirectURI)
	nonce := rand.Text()
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	// Browsers apply form-action to the redirect that follows the form, too.
	h.Set("Content-Security-Policy", fmt.Sprintf(
		"default-src 'none'; style-src 'nonce-%s'; form-action 'self' %s://%s; base-uri 'none'; frame-ancestors 'none'", nonce, back.Scheme, back.Host))
	_ = consentTmpl.Execute(w, map[string]any{
		"Nonce": nonce, "ID": id, "Client": client.ClientName, "Host": back.Host, "Agents": s.mailboxAgents,
	})
}

func (s *Server) handleConsent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	cookie, err := r.Cookie(consentCookie)
	if err != nil {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "open the page again in the same browser")
		return
	}
	g, ok := s.takeGrant(s.consents, hashToken(r.PostFormValue("id")+cookie.Value))
	if !ok {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "this question was answered or has expired; connect again from the client")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: consentCookie, Path: "/oauth/consent", MaxAge: -1})
	g.agent = r.PostFormValue("agent")
	if r.PostFormValue("answer") != "allow" || !s.isMailboxAgent(g.agent) {
		redirectError(w, r, g.req.RedirectURI, "access_denied", g.req.ClientState)
		return
	}
	code := mailboxCodePrefix + rand.Text()
	g.expires = s.now().Add(authCodeTTL)
	if !s.putGrant(s.mailboxCodes, code, g) {
		redirectError(w, r, g.req.RedirectURI, "temporarily_unavailable", g.req.ClientState)
		return
	}
	redirectWithCode(w, r, g.req.RedirectURI, code, g.req.ClientState)
}

func (s *Server) isMailboxAgent(name string) bool {
	for _, a := range s.mailboxAgents {
		if a.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) handleMailboxCodeGrant(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	g, ok := s.takeGrant(s.mailboxCodes, f.Get("code"))
	switch {
	case !ok:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid, used, or expired authorization code")
		return
	case g.req.ClientID != f.Get("client_id") || g.req.RedirectURI != f.Get("redirect_uri"):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri mismatch")
		return
	case !verifyPKCES256(f.Get("code_verifier"), g.req.CodeChallenge):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	case f.Get("resource") != "" && !s.isMailboxResource(f.Get("resource")):
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "invalid resource indicator")
		return
	}
	s.writeMailboxTokens(w, func(t store.MailboxTokens) error {
		return s.store.CreateMailboxConnection(r.Context(), store.MailboxConnection{
			ID: rand.Text(), Agent: g.agent, ClientID: g.req.ClientID, ClientName: g.clientName, CreatedAt: s.now(),
		}, t)
	})
}

func (s *Server) handleMailboxRefresh(w http.ResponseWriter, r *http.Request) {
	s.writeMailboxTokens(w, func(t store.MailboxTokens) error {
		return s.store.RotateMailboxConnection(r.Context(), hashToken(r.PostForm.Get("refresh_token")), r.PostForm.Get("client_id"), s.now(), t)
	})
}

func (s *Server) writeMailboxTokens(w http.ResponseWriter, save func(store.MailboxTokens) error) {
	access, refresh, now := mailboxAccessPrefix+rand.Text()+rand.Text(), mailboxRefreshPrefix+rand.Text()+rand.Text(), s.now()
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
