package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	authRequestTTL  = 10 * time.Minute
	authCodeTTL     = 5 * time.Minute
	accessTokenTTL  = 1 * time.Hour
	refreshTokenTTL = 30 * 24 * time.Hour
)

type OIDCIdentity struct {
	Subject string
	Nonce   string
}

type OIDCProvider interface {
	AuthCodeURL(state, nonce string) string
	ExchangeAndVerify(ctx context.Context, code, expectedNonce string) (OIDCIdentity, error)
}

type Config struct {
	IssuerURL        string
	AllowedGoogleSub string
	Store            *store.Store
	OIDC             OIDCProvider
	MailboxAgents    func() []MailboxAgent // whom a connection to /agents/mcp may act as; nil: no mailbox
	NewMailboxAgent  *NewMailboxAgent      // lets the human add one on the consent page; nil: not offered
	Clock            func() time.Time
}

type Server struct {
	issuer           string
	allowedGoogleSub string
	store            *store.Store
	oidc             OIDCProvider
	now              func() time.Time
	uiCallback       http.HandlerFunc
	registerLimiter  *RateLimiter
	authorizeLimiter *RateLimiter

	mailboxAgents   func() []MailboxAgent
	newMailboxAgent *NewMailboxAgent
	adding          sync.Mutex // one answer with a new agent at a time
	mailboxMu       sync.Mutex
	consents        map[string]mailboxGrant // by hash of the page's id and its cookie
	mailboxCodes    map[string]mailboxGrant
}

// SetUICallback registers a handler for Google OIDC callbacks whose state starts with "ui.".
func (s *Server) SetUICallback(fn http.HandlerFunc) {
	s.uiCallback = fn
}

type subjectCtxKey struct{}

func SubjectFromContext(ctx context.Context) string {
	v, _ := ctx.Value(subjectCtxKey{}).(string)
	return v
}

type clientIDCtxKey struct{}

// ClientIDFromContext returns the OAuth client that RequireBearer authenticated.
func ClientIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(clientIDCtxKey{}).(string)
	return v
}

func NewServer(cfg Config) *Server {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Server{
		issuer:           strings.TrimRight(cfg.IssuerURL, "/"),
		allowedGoogleSub: cfg.AllowedGoogleSub,
		store:            cfg.Store,
		oidc:             cfg.OIDC,
		now:              clock,
		registerLimiter:  NewRateLimiter(10, 30, time.Minute, clock),
		authorizeLimiter: NewRateLimiter(20, 60, time.Minute, clock),
		mailboxAgents:    cfg.MailboxAgents,
		newMailboxAgent:  cfg.NewMailboxAgent,
		consents:         make(map[string]mailboxGrant),
		mailboxCodes:     make(map[string]mailboxGrant),
	}
}

func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("GET /authorize", s.handleAuthorize)
	mux.HandleFunc("GET /oauth/google/callback", s.handleGoogleCallback)
	mux.HandleFunc("POST /token", s.handleToken)
	mux.HandleFunc("POST /revoke", s.handleRevoke)
	s.registerMailboxRoutes(mux)
}

func (s *Server) RequireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authz := r.Header.Get("Authorization")
		if !strings.HasPrefix(authz, "Bearer ") {
			s.writeUnauthorized(w)
			return
		}
		rawToken := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		if rawToken == "" {
			s.writeUnauthorized(w)
			return
		}
		at, err := s.store.ValidateAccessToken(r.Context(), hashToken(rawToken), s.now())
		if err != nil {
			s.writeUnauthorized(w)
			return
		}
		ctx := context.WithValue(r.Context(), subjectCtxKey{}, at.Subject)
		ctx = context.WithValue(ctx, clientIDCtxKey{}, at.ClientID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, s.issuer))
	w.WriteHeader(http.StatusUnauthorized)
}

func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.issuer + "/mcp",
		"authorization_servers":    []string{s.issuer},
		"bearer_methods_supported": []string{"header"},
	})
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, _ *http.Request) {
	s.writeAuthServerMetadata(w, s.issuer)
}

func (s *Server) writeAuthServerMetadata(w http.ResponseWriter, issuer string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/authorize",
		"token_endpoint":                        issuer + "/token",
		"registration_endpoint":                 issuer + "/register",
		"revocation_endpoint":                   issuer + "/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.registerLimiter.Allow(r) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "rate limit exceeded")
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	for _, rawURI := range req.RedirectURIs {
		if !isValidRedirectURI(rawURI) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "unsupported redirect_uri: "+rawURI)
			return
		}
	}
	// Gemini always asks for a client secret. RFC 7591 §3.2.1 lets the server register something else and
	// say so in its answer: everyone is a public client here, and PKCE proves who asked.
	switch req.TokenEndpointAuthMethod {
	case "", "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}
	clientName := req.ClientName
	if clientName == "" {
		clientName = "mcp-client"
	}
	clientID, err := randomToken(24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}
	now := s.now()
	c := store.Client{
		ClientID:                clientID,
		ClientName:              clientName,
		RedirectURIs:            req.RedirectURIs,
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
	}
	if err := s.store.CreateClient(r.Context(), c); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist client")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ClientID,
		"client_name":                c.ClientName,
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": c.TokenEndpointAuthMethod,
		"client_id_issued_at":        c.CreatedAt.Unix(),
	})
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) { s.authorize(w, r, false) }

// authorize starts a login. onlyMailbox is the entrance under /agents, which never leads to /mcp.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, onlyMailbox bool) {
	if !s.authorizeLimiter.Allow(r) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "rate limit exceeded")
		return
	}
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")

	client, err := s.store.GetClient(r.Context(), clientID)
	if err != nil || !slices.Contains(client.RedirectURIs, redirectURI) {
		// Never redirect on invalid client_id or redirect_uri (prevents open redirect).
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid client_id or redirect_uri")
		return
	}

	if q.Get("response_type") != "code" {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_response_type", "response_type must be code")
		return
	}
	challenge := q.Get("code_challenge")
	challengeMethod := q.Get("code_challenge_method")
	if challengeMethod != "S256" || len(challenge) < 43 || len(challenge) > 128 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "PKCE S256 code_challenge is required")
		return
	}
	resource := q.Get("resource")
	if s.isMailboxResource(resource) || onlyMailbox && resource == "" {
		resource = s.issuer + mailboxPath
	} else if onlyMailbox || resource != "" && canonicalResource(resource) != canonicalResource(s.issuer+"/mcp") {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "invalid resource indicator")
		return
	}

	internalState, err := randomToken(24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate state")
		return
	}
	nonce, err := randomToken(24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate nonce")
		return
	}
	authReq := store.AuthRequest{
		State:               internalState,
		ClientID:            client.ClientID,
		RedirectURI:         redirectURI,
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		Scope:               q.Get("scope"),
		ClientState:         q.Get("state"),
		OIDCNonce:           nonce,
		Resource:            resource,
		ExpiresAt:           s.now().Add(authRequestTTL),
	}
	if err := s.store.CreateAuthRequest(r.Context(), authReq); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to store auth request")
		return
	}
	http.Redirect(w, r, s.oidc.AuthCodeURL(internalState, nonce), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	internalState := q.Get("state")
	if strings.HasPrefix(internalState, "ui.") && s.uiCallback != nil {
		s.uiCallback(w, r)
		return
	}
	googleCode := q.Get("code")

	authReq, err := s.store.ConsumeAuthRequest(r.Context(), internalState, s.now())
	if err != nil {
		writeNotice(w, http.StatusBadRequest, noticeLogin)
		return
	}
	if q.Get("error") != "" || googleCode == "" {
		redirectError(w, r, authReq.RedirectURI, "access_denied", authReq.ClientState)
		return
	}

	identity, err := s.oidc.ExchangeAndVerify(r.Context(), googleCode, authReq.OIDCNonce)
	if err != nil {
		redirectError(w, r, authReq.RedirectURI, "access_denied", authReq.ClientState)
		return
	}
	// Enforce single allowed Google account sub (Quint INV: onlyAllowedSubjectHasTokens)
	if identity.Subject == "" || subtle.ConstantTimeCompare([]byte(identity.Subject), []byte(s.allowedGoogleSub)) != 1 {
		redirectError(w, r, authReq.RedirectURI, "access_denied", authReq.ClientState)
		return
	}
	if subtle.ConstantTimeCompare([]byte(identity.Nonce), []byte(authReq.OIDCNonce)) != 1 {
		redirectError(w, r, authReq.RedirectURI, "access_denied", authReq.ClientState)
		return
	}

	if s.isMailboxResource(authReq.Resource) {
		s.askConsent(w, r, authReq)
		return
	}

	rawCode, err := randomToken(32)
	if err != nil {
		redirectError(w, r, authReq.RedirectURI, "server_error", authReq.ClientState)
		return
	}
	codeRec := store.AuthCode{
		CodeHash:      hashToken(rawCode),
		ClientID:      authReq.ClientID,
		RedirectURI:   authReq.RedirectURI,
		CodeChallenge: authReq.CodeChallenge,
		Scope:         authReq.Scope,
		Subject:       identity.Subject,
		Resource:      authReq.Resource,
		ExpiresAt:     s.now().Add(authCodeTTL),
	}
	if err := s.store.CreateAuthCode(r.Context(), codeRec); err != nil {
		redirectError(w, r, authReq.RedirectURI, "server_error", authReq.ClientState)
		return
	}

	redirectWithCode(w, r, authReq.RedirectURI, rawCode, authReq.ClientState)
}

func redirectWithCode(w http.ResponseWriter, r *http.Request, redirectURI, code, clientState string) {
	http.Redirect(w, r, codeURL(redirectURI, code, clientState), http.StatusFound)
}

func codeURL(redirectURI, code, clientState string) string {
	u, _ := url.Parse(redirectURI)
	rq := u.Query()
	rq.Set("code", code)
	if clientState != "" {
		rq.Set("state", clientState)
	}
	u.RawQuery = rq.Encode()
	return u.String()
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}
	if id, _, ok := r.BasicAuth(); ok && r.PostForm.Get("client_id") == "" {
		// A client that asked for client_secret_basic may name itself only here.
		if id, err := url.QueryUnescape(id); err == nil {
			r.PostForm.Set("client_id", id)
		}
	}
	switch grant := r.PostForm.Get("grant_type"); {
	case grant == "authorization_code" && strings.HasPrefix(r.PostForm.Get("code"), mailboxCodePrefix):
		s.handleMailboxCodeGrant(w, r)
	case grant == "refresh_token" && strings.HasPrefix(r.PostForm.Get("refresh_token"), mailboxRefreshPrefix):
		s.handleMailboxRefresh(w, r)
	case grant == "authorization_code":
		s.handleAuthCodeGrant(w, r)
	case grant == "refresh_token":
		s.handleRefreshTokenGrant(w, r)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "unsupported grant_type")
	}
}

func (s *Server) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request) {
	rawCode := r.PostForm.Get("code")
	clientID := r.PostForm.Get("client_id")
	redirectURI := r.PostForm.Get("redirect_uri")
	verifier := r.PostForm.Get("code_verifier")

	if rawCode == "" || clientID == "" || redirectURI == "" || verifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing required parameters")
		return
	}

	now := s.now()
	codeRec, err := s.store.ConsumeAuthCode(r.Context(), hashToken(rawCode), now)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid, used, or expired authorization code")
		return
	}
	if codeRec.ClientID != clientID || codeRec.RedirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri mismatch")
		return
	}
	if !verifyPKCES256(verifier, codeRec.CodeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}

	famID, err1 := randomToken(16)
	rawAccess, err2 := randomToken(32)
	rawRefresh, err3 := randomToken(32)
	if err1 != nil || err2 != nil || err3 != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate tokens")
		return
	}

	err = s.store.CreateTokenFamilyAndTokens(
		r.Context(),
		store.TokenFamily{
			FamilyID:  famID,
			ClientID:  codeRec.ClientID,
			Subject:   codeRec.Subject,
			Scope:     codeRec.Scope,
			CreatedAt: now,
		},
		store.AccessToken{
			TokenHash: hashToken(rawAccess),
			FamilyID:  famID,
			ClientID:  codeRec.ClientID,
			Subject:   codeRec.Subject,
			Scope:     codeRec.Scope,
			Resource:  codeRec.Resource,
			ExpiresAt: now.Add(accessTokenTTL),
		},
		store.RefreshToken{
			TokenHash: hashToken(rawRefresh),
			FamilyID:  famID,
			ExpiresAt: now.Add(refreshTokenTTL),
			CreatedAt: now,
		},
	)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist tokens")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  rawAccess,
		"refresh_token": rawRefresh,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenTTL.Seconds()),
		"scope":         codeRec.Scope,
	})
}

func (s *Server) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request) {
	rawRefresh := r.PostForm.Get("refresh_token")
	clientID := r.PostForm.Get("client_id")
	if rawRefresh == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing refresh_token or client_id")
		return
	}

	oldHash := hashToken(rawRefresh)
	_, fam, err := s.store.LookupRefreshToken(r.Context(), oldHash)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh_token")
		return
	}

	rawNewAccess, err1 := randomToken(32)
	rawNewRefresh, err2 := randomToken(32)
	if err1 != nil || err2 != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate rotated tokens")
		return
	}
	if c, err := s.store.GetClient(r.Context(), clientID); err == nil && keepsRefreshToken(c.RedirectURIs) {
		rawNewRefresh = rawRefresh
	}

	now := s.now()
	err = s.store.RotateRefreshToken(
		r.Context(),
		oldHash,
		clientID,
		now,
		store.AccessToken{
			TokenHash: hashToken(rawNewAccess),
			FamilyID:  fam.FamilyID,
			ClientID:  fam.ClientID,
			Subject:   fam.Subject,
			Scope:     fam.Scope,
			ExpiresAt: now.Add(accessTokenTTL),
		},
		store.RefreshToken{
			TokenHash:  hashToken(rawNewRefresh),
			FamilyID:   fam.FamilyID,
			ParentHash: oldHash,
			ExpiresAt:  now.Add(refreshTokenTTL),
			CreatedAt:  now,
		},
	)
	if err != nil {
		if errors.Is(err, store.ErrTokenReuse) || errors.Is(err, store.ErrRevoked) ||
			errors.Is(err, store.ErrExpired) || errors.Is(err, store.ErrClientMatch) ||
			errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token rejected")
			return
		}
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to rotate refresh token")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  rawNewAccess,
		"refresh_token": rawNewRefresh,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenTTL.Seconds()),
		"scope":         fam.Scope,
	})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}
	rawToken := r.PostForm.Get("token")
	if strings.HasPrefix(rawToken, mailboxAccessPrefix) || strings.HasPrefix(rawToken, mailboxRefreshPrefix) {
		_ = s.store.DeleteMailboxConnectionByToken(r.Context(), hashToken(rawToken))
	} else if rawToken != "" {
		_ = s.store.RevokeToken(r.Context(), hashToken(rawToken))
	}
	w.WriteHeader(http.StatusOK)
}

func verifyPKCES256(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func canonicalResource(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostPort := host
	if port != "" {
		hostPort = host + ":" + port
	}
	p := strings.TrimRight(u.Path, "/")
	return scheme + "://" + hostPort + p
}

func isValidRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		return h == "127.0.0.1" || h == "localhost" || h == "::1"
	}
	return false
}

func redirectError(w http.ResponseWriter, r *http.Request, redirectURI, errCode, clientState string) {
	http.Redirect(w, r, errorURL(redirectURI, errCode, clientState), http.StatusFound)
}

func errorURL(redirectURI, errCode, clientState string) string {
	u, _ := url.Parse(redirectURI)
	q := u.Query()
	q.Set("error", errCode)
	if clientState != "" {
		q.Set("state", clientState)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}
