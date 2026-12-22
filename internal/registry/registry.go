package registry

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type ServerState string

const (
	StatePending  ServerState = "Pending"
	StateOnline   ServerState = "Online"
	StateDegraded ServerState = "Degraded"
)

var validServerNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type ResourceDef struct {
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

type ProbeResult struct {
	Tools     []ToolDef
	Resources []ResourceDef
}

type Prober interface {
	Probe(ctx context.Context, serverName, serverURL string) (ProbeResult, error)
}

type RegisterRequest struct {
	Name         string            `json:"name"`
	URL          string            `json:"url"`
	UIURL        string            `json:"ui_url,omitempty"`
	AuthToken    string            `json:"auth_token,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	TTLSec       int               `json:"ttl_sec"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

type authTokenCtxKey struct{}

// WithBackendAuthToken attaches a backend Bearer token to ctx for outbound MCP calls.
func WithBackendAuthToken(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, authTokenCtxKey{}, token)
}

// BackendAuthTokenFromContext retrieves the backend Bearer token from ctx, if any.
func BackendAuthTokenFromContext(ctx context.Context) string {
	v, _ := ctx.Value(authTokenCtxKey{}).(string)
	return v
}

type ExposedTool struct {
	ExposedName string
	Server      string
	ServerURL   string
	AuthToken   string `json:"-"`
	Builtin     bool   `json:"-"` // served by the gateway itself
	Tool        ToolDef
}

type ExposedResource struct {
	ExposedPath string
	Server      string
	ServerURL   string
	AuthToken   string `json:"-"`
	Resource    ResourceDef
}

type ServerSnapshot struct {
	Name       string            `json:"name"`
	URL        string            `json:"url"`
	UIURL      string            `json:"ui_url,omitempty"`
	State      ServerState       `json:"state"`
	ExpiresAt  time.Time         `json:"expires_at"`
	TTLRemSec  int               `json:"ttl_remaining_sec"`
	Tools      []ToolDef         `json:"tools"`
	Resources  []ResourceDef     `json:"resources"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	LastError  string            `json:"last_error,omitempty"`
}

type serverEntry struct {
	name      string
	url       string
	uiURL     string
	authToken string
	static    bool
	state     ServerState
	expiresAt time.Time
	tools     []ToolDef
	resources []ResourceDef
	metadata  map[string]string
	lastError string
	probeGen  uint64
}

type Config struct {
	Prober        Prober
	ProbeTimeout  time.Duration
	InternalToken string
	Clock         func() time.Time
}

type Registry struct {
	mu            sync.RWMutex
	servers       map[string]*serverEntry
	builtins      map[string]ToolDef
	prober        Prober
	probeTimeout  time.Duration
	internalToken string
	now           func() time.Time
}

func New(cfg Config) *Registry {
	timeout := cfg.ProbeTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Registry{
		servers:       make(map[string]*serverEntry),
		builtins:      make(map[string]ToolDef),
		prober:        cfg.Prober,
		probeTimeout:  timeout,
		internalToken: cfg.InternalToken,
		now:           clock,
	}
}

func (r *Registry) StartSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.SweepExpired()
			}
		}
	}()
}

// RegisterBuiltin reserves an unqualified name for a tool of the gateway itself. A backend tool
// with the same name is always exposed as <server>:<tool>.
func (r *Registry) RegisterBuiltin(tool ToolDef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.builtins[tool.Name] = tool
}

// RegisterStatic mounts a permanent local backend (e.g. stdio://esp32s3-hw) that does not expire via TTL.
func (r *Registry) RegisterStatic(name, serverURL string) error {
	if !validServerNameRe.MatchString(name) {
		return errors.New("invalid server name")
	}
	u, err := url.Parse(serverURL)
	if err != nil || (u.Scheme != "stdio" && u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid static server url")
	}
	r.mu.Lock()
	var gen uint64 = 1
	if old, ok := r.servers[name]; ok {
		gen = old.probeGen + 1
	}
	r.servers[name] = &serverEntry{
		name:     name,
		url:      serverURL,
		static:   true,
		state:    StatePending,
		probeGen: gen,
	}
	r.mu.Unlock()

	if r.prober != nil {
		go r.runProbe(name, serverURL, "", gen)
	}
	return nil
}

func (r *Registry) RegisterOrHeartbeat(req RegisterRequest) error {
	if !validServerNameRe.MatchString(req.Name) {
		return errors.New("invalid server name")
	}
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("invalid server url")
	}
	if req.TTLSec < 5 || req.TTLSec > 300 {
		return errors.New("ttl_sec must be between 5 and 300")
	}

	now := r.now()
	expiresAt := now.Add(time.Duration(req.TTLSec) * time.Second)

	r.mu.Lock()
	existing, ok := r.servers[req.Name]
	needsProbe := false
	var gen uint64

	if ok && (existing.static || now.Before(existing.expiresAt)) {
		existing.expiresAt = expiresAt
		if req.Metadata != nil {
			existing.metadata = req.Metadata
		}
		if req.AuthToken != "" {
			existing.authToken = req.AuthToken
		}
		existing.uiURL = req.UIURL
		if existing.url != req.URL || existing.state == StateDegraded {
			existing.url = req.URL
			existing.state = StatePending
			existing.probeGen++
			gen = existing.probeGen
			needsProbe = true
		}
	} else {
		gen = 1
		if ok {
			gen = existing.probeGen + 1
		}
		r.servers[req.Name] = &serverEntry{
			name:      req.Name,
			url:       req.URL,
			uiURL:     req.UIURL,
			authToken: req.AuthToken,
			state:     StatePending,
			expiresAt: expiresAt,
			metadata:  req.Metadata,
			probeGen:  gen,
		}
		needsProbe = true
	}
	probeToken := r.servers[req.Name].authToken
	r.mu.Unlock()

	if needsProbe && r.prober != nil {
		go r.runProbe(req.Name, req.URL, probeToken, gen)
	}
	return nil
}

func (r *Registry) runProbe(name, serverURL, authToken string, gen uint64) {
	ctx, cancel := context.WithTimeout(WithBackendAuthToken(context.Background(), authToken), r.probeTimeout)
	defer cancel()

	res, err := r.prober.Probe(ctx, name, serverURL)

	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.servers[name]
	if !ok || entry.probeGen != gen || (!entry.static && !r.now().Before(entry.expiresAt)) {
		return
	}
	if err != nil {
		entry.state = StateDegraded
		entry.tools = nil
		entry.resources = nil
		entry.lastError = err.Error()
		return
	}
	entry.state = StateOnline
	entry.tools = res.Tools
	entry.resources = res.Resources
	entry.lastError = ""
}

func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	delete(r.servers, name)
	r.mu.Unlock()
}

func (r *Registry) SweepExpired() {
	now := r.now()
	r.mu.Lock()
	for name, e := range r.servers {
		if !e.static && !now.Before(e.expiresAt) {
			delete(r.servers, name)
		}
	}
	r.mu.Unlock()
}

func (r *Registry) ListServers() []ServerSnapshot {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]ServerSnapshot, 0, len(r.servers))
	for _, e := range r.servers {
		if !e.static && !now.Before(e.expiresAt) {
			continue
		}
		out = append(out, snapshotFromEntry(e, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r *Registry) GetServer(name string) (ServerSnapshot, bool) {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()

	e, ok := r.servers[name]
	if !ok || (!e.static && !now.Before(e.expiresAt)) {
		return ServerSnapshot{}, false
	}
	return snapshotFromEntry(e, now), true
}

func (r *Registry) GetServerAuthToken(name string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.servers[name]; ok {
		return e.authToken
	}
	return ""
}

func snapshotFromEntry(e *serverEntry, now time.Time) ServerSnapshot {
	rem := 0
	if e.static {
		rem = -1
	} else {
		rem = int(e.expiresAt.Sub(now).Seconds())
		if rem < 0 {
			rem = 0
		}
	}
	tools := append([]ToolDef(nil), e.tools...)
	resources := append([]ResourceDef(nil), e.resources...)
	return ServerSnapshot{
		Name:      e.name,
		URL:       e.url,
		UIURL:     e.uiURL,
		State:     e.state,
		ExpiresAt: e.expiresAt,
		TTLRemSec: rem,
		Tools:     tools,
		Resources: resources,
		Metadata:  e.metadata,
		LastError: e.lastError,
	}
}

func (r *Registry) ListExposedTools() []ExposedTool {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Count how many Online, unexpired servers expose each tool name
	counts := make(map[string]int)
	var online []*serverEntry
	for _, e := range r.servers {
		if e.state == StateOnline && (e.static || now.Before(e.expiresAt)) {
			online = append(online, e)
			for _, t := range e.tools {
				counts[t.Name]++
			}
		}
	}

	var out []ExposedTool
	for name, t := range r.builtins {
		counts[name]++
		out = append(out, ExposedTool{ExposedName: name, Server: "gateway", Builtin: true, Tool: t})
	}
	for _, e := range online {
		for _, t := range e.tools {
			exposed := t.Name
			if counts[t.Name] > 1 {
				exposed = e.name + ":" + t.Name
			}
			out = append(out, ExposedTool{
				ExposedName: exposed,
				Server:      e.name,
				ServerURL:   e.url,
				AuthToken:   e.authToken,
				Tool:        t,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExposedName < out[j].ExposedName })
	return out
}

func (r *Registry) ResolveTool(exposedName string) (ExposedTool, bool) {
	for _, t := range r.ListExposedTools() {
		if t.ExposedName == exposedName {
			return t, true
		}
	}
	return ExposedTool{}, false
}

func (r *Registry) ResolveServerTool(serverName, toolName string) (ExposedTool, bool) {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()

	e, ok := r.servers[serverName]
	if !ok || e.state != StateOnline || (!e.static && !now.Before(e.expiresAt)) {
		return ExposedTool{}, false
	}
	for _, t := range e.tools {
		if t.Name == toolName {
			return ExposedTool{
				ExposedName: serverName + ":" + toolName,
				Server:      e.name,
				ServerURL:   e.url,
				AuthToken:   e.authToken,
				Tool:        t,
			}, true
		}
	}
	return ExposedTool{}, false
}

func (r *Registry) ListExposedResources() []ExposedResource {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()

	counts := make(map[string]int)
	var online []*serverEntry
	for _, e := range r.servers {
		if e.state == StateOnline && (e.static || now.Before(e.expiresAt)) {
			online = append(online, e)
			for _, res := range e.resources {
				key := resourcePathName(res)
				counts[key]++
			}
		}
	}

	var out []ExposedResource
	for _, e := range online {
		for _, res := range e.resources {
			key := resourcePathName(res)
			exposed := key
			if counts[key] > 1 {
				exposed = e.name + "/" + key
			}
			out = append(out, ExposedResource{
				ExposedPath: exposed,
				Server:      e.name,
				ServerURL:   e.url,
				AuthToken:   e.authToken,
				Resource:    res,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExposedPath < out[j].ExposedPath })
	return out
}

func resourcePathName(res ResourceDef) string {
	if res.Name != "" {
		return strings.TrimLeft(res.Name, "/")
	}
	return strings.TrimLeft(res.URI, "/")
}

// GetServerUIURL returns the upstream UI URL for an Online, unexpired server.
func (r *Registry) GetServerUIURL(name string) (string, bool) {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.servers[name]
	if !ok || e.uiURL == "" {
		return "", false
	}
	if e.state != StateOnline || (!e.static && !now.Before(e.expiresAt)) {
		return "", false
	}
	return e.uiURL, true
}

func (r *Registry) RegisterInternalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/register", r.requireInternalAuth(r.handleRegister))
	mux.HandleFunc("DELETE /internal/register/{name}", r.requireInternalAuth(r.handleUnregister))
	mux.HandleFunc("GET /internal/status", r.requireInternalAuth(r.handleStatus))
}

func (r *Registry) requireInternalAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if r.internalToken != "" {
			authz := req.Header.Get("Authorization")
			got := strings.TrimPrefix(authz, "Bearer ")
			if !strings.HasPrefix(authz, "Bearer ") || subtle.ConstantTimeCompare([]byte(got), []byte(r.internalToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, req)
	}
}

func (r *Registry) handleRegister(w http.ResponseWriter, req *http.Request) {
	var body RegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 64*1024)).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if err := r.RegisterOrHeartbeat(body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "accepted",
		"name":   body.Name,
	})
}

func (r *Registry) handleUnregister(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	r.Unregister(name)
	w.WriteHeader(http.StatusNoContent)
}

func (r *Registry) handleStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"servers": r.ListServers(),
	})
}
