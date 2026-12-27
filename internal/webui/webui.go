package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/setup"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	sessionCookieName = "mcp_ui_session"
	loginStateTTL     = 10 * time.Minute
	sessionTTL        = 12 * time.Hour
)

type Config struct {
	IssuerURL        string
	AllowedGoogleSub string
	InternalToken    string
	Store            *store.Store
	OIDC             oauth.OIDCProvider
	Registry         *registry.Registry
	Dispatcher       *dispatcher.Dispatcher
	Setup            *setup.Service     // needs Attention
	Attention        *attention.Service // nil leaves the attention screens out
	Mailbox          *mailbox.Service   // nil leaves the mailbox screens out
	AttentionStale   time.Duration      // silence after which a running source is "unknown"
	PhoneEnabled     bool               // ntfy delivery is configured
	TalkURL          string             // mcp-talk; empty hides the links
	Clock            func() time.Time
}

type Server struct {
	issuer           string
	allowedGoogleSub string
	internalToken    string
	secureCookie     bool
	store            *store.Store
	oidc             oauth.OIDCProvider
	reg              *registry.Registry
	disp             *dispatcher.Dispatcher
	now              func() time.Time
	loginLimiter     *oauth.RateLimiter
	attn             *attention.Service
	setup            *setup.Service
	box              *mailbox.Service
	attentionStale   time.Duration
	phoneOn          bool
	talkURL          string
}

func NewServer(cfg Config) *Server {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	issuer := strings.TrimRight(cfg.IssuerURL, "/")
	return &Server{
		issuer:           issuer,
		allowedGoogleSub: cfg.AllowedGoogleSub,
		internalToken:    cfg.InternalToken,
		secureCookie:     strings.HasPrefix(issuer, "https://"),
		store:            cfg.Store,
		oidc:             cfg.OIDC,
		reg:              cfg.Registry,
		disp:             cfg.Dispatcher,
		now:              clock,
		loginLimiter:     oauth.NewRateLimiter(20, 60, time.Minute, clock),
		attn:             cfg.Attention,
		setup:            cfg.Setup,
		box:              cfg.Mailbox,
		attentionStale:   cfg.AttentionStale,
		phoneOn:          cfg.PhoneEnabled,
		talkURL:          cfg.TalkURL,
	}
}

func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/", http.StatusFound)
	})
	mux.HandleFunc("GET /ui/login", s.handleLogin)
	mux.HandleFunc("POST /ui/logout", s.handleLogout)
	mux.HandleFunc("GET /ui/{$}", s.handleDashboard)
	mux.HandleFunc("GET /ui/api/status", s.handleAPIStatus)
	if s.attn != nil {
		s.registerAttentionRoutes(mux)
	}
	if s.box != nil {
		s.registerMailboxRoutes(mux)
	}
	mux.HandleFunc("/ui/proxy/{server}", s.handleProxyRedirect)
	mux.HandleFunc("/ui/proxy/{server}/{rest...}", s.handleProxy)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.loginLimiter.Allow(r) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	rawState, err := randomToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	nonce, err := randomToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	state := "ui." + rawState
	returnTo := sanitizeReturnTo(r.URL.Query().Get("next"))
	if err := s.store.CreateUILoginState(r.Context(), store.UILoginState{
		State:     state,
		Nonce:     nonce,
		ReturnTo:  returnTo,
		ExpiresAt: s.now().Add(loginStateTTL),
	}); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, s.oidc.AuthCodeURL(state, nonce), http.StatusFound)
}

// HandleCallback is invoked by oauth.Server when Google redirects back with a "ui." state.
func (s *Server) HandleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	code := q.Get("code")
	if !strings.HasPrefix(state, "ui.") {
		http.Error(w, "invalid state", http.StatusBadRequest)
		return
	}
	st, err := s.store.ConsumeUILoginState(r.Context(), state, s.now())
	if err != nil {
		http.Error(w, "invalid or expired login state", http.StatusBadRequest)
		return
	}
	if q.Get("error") != "" || code == "" {
		http.Error(w, "google login cancelled", http.StatusForbidden)
		return
	}

	identity, err := s.oidc.ExchangeAndVerify(r.Context(), code, st.Nonce)
	if err != nil {
		http.Error(w, "google authentication failed", http.StatusForbidden)
		return
	}
	// Absolute gatekeeper: enforce single allowed Google account sub (Quint INV: inv_single_sub_only)
	if identity.Subject == "" || subtle.ConstantTimeCompare([]byte(identity.Subject), []byte(s.allowedGoogleSub)) != 1 {
		http.Error(w, "forbidden: account not allowed", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(identity.Nonce), []byte(st.Nonce)) != 1 {
		http.Error(w, "oidc nonce mismatch", http.StatusForbidden)
		return
	}

	rawSession, err := randomToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	csrfToken, err := randomToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	now := s.now()
	if err := s.store.CreateUISession(r.Context(), store.UISession{
		SessionHash: hashToken(rawSession),
		Subject:     identity.Subject,
		CSRFToken:   csrfToken,
		ExpiresAt:   now.Add(sessionTTL),
		CreatedAt:   now,
	}); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawSession,
		Path:     "/ui",
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	http.Redirect(w, r, sanitizeReturnTo(st.ReturnTo), http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	_ = s.store.RevokeUISession(r.Context(), sess.SessionHash)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/ui",
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	http.Redirect(w, r, "/ui/login", http.StatusFound)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ui/" {
		http.NotFound(w, r)
		return
	}
	sess, ok := s.authenticate(r)
	if !ok {
		http.Redirect(w, r, "/ui/login?next=/ui/", http.StatusFound)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashboardTmpl.Execute(w, map[string]any{
		"CSRFToken": sess.CSRFToken,
		"Attention": s.attn != nil,
		"Mailbox":   s.box != nil,
	})
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")

	type serverView struct {
		Name      string `json:"name"`
		State     string `json:"state"`
		Tools     int    `json:"tools"`
		TTLRemSec int    `json:"ttl_remaining_sec"`
		HasUI     bool   `json:"has_ui"`
		ProxyPath string `json:"proxy_path,omitempty"`
		LastError string `json:"last_error,omitempty"`
	}
	snaps := s.reg.ListServers()
	servers := make([]serverView, 0, len(snaps))
	for _, snap := range snaps {
		sv := serverView{
			Name:      snap.Name,
			State:     string(snap.State),
			Tools:     len(snap.Tools),
			TTLRemSec: snap.TTLRemSec,
			HasUI:     snap.UIURL != "",
			LastError: snap.LastError,
		}
		if snap.UIURL != "" && snap.State == registry.StateOnline {
			sv.ProxyPath = "/ui/proxy/" + snap.Name + "/"
		}
		servers = append(servers, sv)
	}
	var jobs []dispatcher.JobSnapshot
	if s.disp != nil {
		jobs = s.disp.ListJobs()
	}
	if jobs == nil {
		jobs = []dispatcher.JobSnapshot{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"servers": servers,
		"jobs":    jobs,
	})
}

func (s *Server) handleProxyRedirect(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); !ok {
		s.denyProxy(w, r)
		return
	}
	server := r.PathValue("server")
	http.Redirect(w, r, "/ui/proxy/"+server+"/", http.StatusFound)
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); !ok {
		s.denyProxy(w, r)
		return
	}
	server := r.PathValue("server")
	rest := r.PathValue("rest")
	for _, seg := range strings.Split(rest, "/") {
		if seg == ".." {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
	}
	uiURLStr, ok := s.reg.GetServerUIURL(server)
	if !ok {
		http.Error(w, "server ui unavailable", http.StatusNotFound)
		return
	}
	target, err := url.Parse(uiURLStr)
	if err != nil {
		http.Error(w, "invalid upstream ui url", http.StatusBadGateway)
		return
	}

	basePath := strings.TrimRight(target.Path, "/")
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1, // Immediate flush for SSE text/event-stream
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = basePath + "/" + rest
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
			// Quint INV: inv_cookie_never_leaked_upstream
			pr.Out.Header.Del("Cookie")
			if s.internalToken != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+s.internalToken)
			} else {
				pr.Out.Header.Del("Authorization")
			}
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(rw, "upstream ui unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (s *Server) denyProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
		next := sanitizeReturnTo(r.URL.Path)
		http.Redirect(w, r, "/ui/login?next="+url.QueryEscape(next), http.StatusFound)
		return
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (s *Server) authenticate(r *http.Request) (store.UISession, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return store.UISession{}, false
	}
	sess, err := s.store.GetUISession(r.Context(), hashToken(cookie.Value), s.now())
	if err != nil {
		return store.UISession{}, false
	}
	if subtle.ConstantTimeCompare([]byte(sess.Subject), []byte(s.allowedGoogleSub)) != 1 {
		return store.UISession{}, false
	}
	return sess, true
}

func sanitizeReturnTo(raw string) string {
	if strings.HasPrefix(raw, "/ui/") && !strings.HasPrefix(raw, "//") && !strings.Contains(raw, "..") {
		return raw
	}
	return "/ui/"
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
}

func randomToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("rand: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

var dashboardTmpl = template.Must(template.New("dashboard").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>MCP Gateway Console</title>
<style>
  :root { color-scheme: dark; --bg: #0f1117; --card: #181b23; --border: #2a2f3d; --text: #e6edf3; --muted: #8b949e; --ok: #3fb950; --warn: #d29922; --accent: #58a6ff; }
  body { margin: 0; font-family: system-ui, -apple-system, sans-serif; background: var(--bg); color: var(--text); }
  header { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 14px 24px; border-bottom: 1px solid var(--border); background: var(--card); }
  nav { display: flex; gap: 8px; }
  h1 { margin: 0; font-size: 18px; }
  main { max-width: 1000px; margin: 24px auto; padding: 0 16px; display: grid; gap: 20px; }
  section { background: var(--card); border: 1px solid var(--border); border-radius: 10px; padding: 16px; }
  h2 { margin: 0 0 12px; font-size: 15px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.05em; }
  table { width: 100%; border-collapse: collapse; font-size: 14px; }
  th, td { text-align: left; padding: 8px 10px; border-bottom: 1px solid var(--border); }
  .badge { display: inline-block; padding: 2px 8px; border-radius: 99px; font-size: 12px; font-weight: 600; }
  .online { background: rgba(63,185,80,.15); color: var(--ok); }
  .other { background: rgba(210,153,34,.15); color: var(--warn); }
  a.btn, button.btn { display: inline-block; padding: 6px 12px; border-radius: 6px; border: 1px solid var(--border); background: #21262d; color: var(--accent); text-decoration: none; cursor: pointer; font-size: 13px; white-space: nowrap; }
  a.btn:hover, button.btn:hover { background: #30363d; }
</style>
</head>
<body>
<header>
  <h1>MCP Gateway Console</h1>
  <nav>{{if .Attention}}<a class="btn" href="/ui/attention">ベル</a>{{end}}{{if .Mailbox}}<a class="btn" href="/ui/mailbox">受信箱</a>{{end}}</nav>
  <form method="post" action="/ui/logout">
    <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
    <button class="btn" type="submit">Sign out</button>
  </form>
</header>
<main>
  <section>
    <h2>MCP Servers</h2>
    <table>
      <thead><tr><th>Server</th><th>State</th><th>Tools</th><th>TTL</th><th>WebUI</th></tr></thead>
      <tbody id="servers"><tr><td colspan="5">Loading...</td></tr></tbody>
    </table>
  </section>
  <section>
    <h2>Gateway Jobs</h2>
    <table>
      <thead><tr><th>Job ID</th><th>Tool</th><th>State</th><th>Started</th></tr></thead>
      <tbody id="jobs"><tr><td colspan="4">Loading...</td></tr></tbody>
    </table>
  </section>
</main>
<script>
async function refresh() {
  try {
    const res = await fetch('/ui/api/status', { credentials: 'same-origin' });
    if (res.status === 401) { location.href = '/ui/login'; return; }
    const data = await res.json();
    const sEl = document.getElementById('servers');
    if (!data.servers.length) {
      sEl.innerHTML = '<tr><td colspan="5">No servers registered</td></tr>';
    } else {
      sEl.innerHTML = data.servers.map(s => {
        const cls = s.state === 'Online' ? 'online' : 'other';
        const ui = s.proxy_path ? '<a class="btn" href="' + s.proxy_path + '">Open WebUI</a>' : '-';
        return '<tr><td>' + s.name + '</td><td><span class="badge ' + cls + '">' + s.state + '</span></td><td>' + s.tools + '</td><td>' + s.ttl_remaining_sec + 's</td><td>' + ui + '</td></tr>';
      }).join('');
    }
    const jEl = document.getElementById('jobs');
    if (!data.jobs.length) {
      jEl.innerHTML = '<tr><td colspan="4">No active or recent jobs</td></tr>';
    } else {
      jEl.innerHTML = data.jobs.map(j => '<tr><td>' + j.job_id + '</td><td>' + (j.tool || '') + '</td><td>' + j.state + '</td><td>' + (j.created_at || '') + '</td></tr>').join('');
    }
  } catch (e) {}
}
refresh();
setInterval(refresh, 5000);
</script>
</body>
</html>
`))
