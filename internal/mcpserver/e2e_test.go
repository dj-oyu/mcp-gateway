package mcpserver_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/mcpserver"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

type stubOIDC struct{ sub string }

func (s *stubOIDC) AuthCodeURL(state, nonce string) string {
	return "https://accounts.google.com/auth?state=" + url.QueryEscape(state) + "&nonce=" + url.QueryEscape(nonce)
}
func (s *stubOIDC) ExchangeAndVerify(_ context.Context, _, expectedNonce string) (oauth.OIDCIdentity, error) {
	return oauth.OIDCIdentity{Subject: s.sub, Nonce: expectedNonce}, nil
}

func startMockWorker(t *testing.T, serverName string, tools []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
		case "tools/list":
			var list []map[string]any
			for _, tn := range tools {
				list = append(list, map[string]any{"name": tn, "description": serverName + " " + tn})
			}
			result = map[string]any{"tools": list}
		case "resources/list":
			result = map[string]any{"resources": []any{}}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": fmt.Sprintf("worker=%s tool=%s tag=%v", serverName, p.Name, p.Arguments["tag"])},
				},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
}

// oauthLogin runs the whole OAuth 2.1 flow of a new client.
func oauthLogin(t *testing.T, pubMux http.Handler, clientName string) (clientID, accessToken string) {
	t.Helper()
	regBody, _ := json.Marshal(map[string]any{"client_name": clientName, "redirect_uris": []string{"http://127.0.0.1:9999/cb"}})
	dcrRec := httptest.NewRecorder()
	pubMux.ServeHTTP(dcrRec, httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(regBody)))
	var dcr struct{ ClientID string `json:"client_id"` }
	_ = json.Unmarshal(dcrRec.Body.Bytes(), &dcr)

	verifier := "e2e-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authQ := url.Values{
		"response_type": {"code"}, "client_id": {dcr.ClientID},
		"redirect_uri": {"http://127.0.0.1:9999/cb"}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"},
	}
	authRec := httptest.NewRecorder()
	pubMux.ServeHTTP(authRec, httptest.NewRequest(http.MethodGet, "/authorize?"+authQ.Encode(), nil))
	gLoc, _ := url.Parse(authRec.Header().Get("Location"))

	cbRec := httptest.NewRecorder()
	pubMux.ServeHTTP(cbRec, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=g&state="+url.QueryEscape(gLoc.Query().Get("state")), nil))
	cbLoc, _ := url.Parse(cbRec.Header().Get("Location"))

	tokForm := url.Values{
		"grant_type": {"authorization_code"}, "code": {cbLoc.Query().Get("code")},
		"client_id": {dcr.ClientID}, "redirect_uri": {"http://127.0.0.1:9999/cb"},
		"code_verifier": {verifier},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	pubMux.ServeHTTP(tokRec, tokReq)
	var tok struct{ AccessToken string `json:"access_token"` }
	_ = json.Unmarshal(tokRec.Body.Bytes(), &tok)
	if tok.AccessToken == "" {
		t.Fatalf("failed to obtain access token: %s", tokRec.Body.String())
	}
	return dcr.ClientID, tok.AccessToken
}

func TestE2E_OAuthDiscoveryVFSAndZeroCrossTalk(t *testing.T) {
	// 1. Start two independent mock MCP workers
	espWorker := startMockWorker(t, "esp-broker", []string{"status", "flash"})
	defer espWorker.Close()
	piWorker := startMockWorker(t, "pi-sandbox", []string{"status", "pi_run"})
	defer piWorker.Close()

	// 2. Wire full Gateway stack
	st, err := store.Open(filepath.Join(t.TempDir(), "e2e.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	oauthSrv := oauth.NewServer(oauth.Config{
		IssuerURL:        "https://sbc.ts.net",
		AllowedGoogleSub: "owner-sub",
		Store:            st,
		OIDC:             &stubOIDC{sub: "owner-sub"},
	})
	cli := mcpclient.New(espWorker.Client())
	reg := registry.New(registry.Config{Prober: cli, ProbeTimeout: 2 * time.Second})
	disp := dispatcher.New(cli, time.Hour)
	vfsExec := vfs.New(reg, disp, cli)
	vfsExec.MountAttention(attention.New(attention.Config{Store: st}))
	mcpSrv := mcpserver.New(vfsExec, nil)

	pubMux := http.NewServeMux()
	oauthSrv.RegisterRoutes(pubMux)
	pubMux.Handle("/mcp", oauthSrv.RequireBearer(attention.IdentifyAgent(oauth.ClientIDFromContext, mcpSrv)))

	intMux := http.NewServeMux()
	reg.RegisterInternalRoutes(intMux)

	// 3. Register both workers via Internal API (:9090) — esp-broker with a secret auth_token
	for name, u := range map[string]string{"esp-broker": espWorker.URL, "pi-sandbox": piWorker.URL} {
		reqObj := registry.RegisterRequest{Name: name, URL: u, TTLSec: 60}
		if name == "esp-broker" {
			reqObj.AuthToken = "cpk_never_expose_me_in_status"
		}
		body, _ := json.Marshal(reqObj)
		rec := httptest.NewRecorder()
		intMux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/register", bytes.NewReader(body)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("register %s failed: %d", name, rec.Code)
		}
	}
	// Verify auth_token is NEVER leaked in /internal/status
	stRec := httptest.NewRecorder()
	intMux.ServeHTTP(stRec, httptest.NewRequest(http.MethodGet, "/internal/status", nil))
	if strings.Contains(stRec.Body.String(), "cpk_never_expose_me_in_status") {
		t.Fatalf("secret auth_token leaked in /internal/status: %s", stRec.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, ok1 := reg.ResolveTool("flash")
		_, ok2 := reg.ResolveTool("pi_run")
		if ok1 && ok2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 4. Complete OAuth 2.1 flow to obtain Bearer access token
	clientID, accessToken := oauthLogin(t, pubMux, "gemini-cli")

	callMCP := func(sessionID string, id int, method string, params any) (*httptest.ResponseRecorder, map[string]any) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		rec := httptest.NewRecorder()
		pubMux.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}

	// 5. Initialize session & verify tools/list exposes ONLY mcp_exec
	initRec, initResp := callMCP("", 1, "initialize", map[string]any{})
	instructions, _ := initResp["result"].(map[string]any)["instructions"].(string)
	if !strings.Contains(instructions, "/mcp/tools/notify") || len([]rune(instructions)) > 512 {
		t.Fatalf("instructions = %q", instructions)
	}
	sid := initRec.Header().Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("missing Mcp-Session-Id")
	}

	_, listResp := callMCP(sid, 2, "tools/list", map[string]any{})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "mcp_exec" {
		t.Fatalf("expected single tool mcp_exec, got %+v", tools)
	}
	if desc := tools[0].(map[string]any)["description"].(string); !strings.HasPrefix(desc, "Notify the user's phone") {
		t.Fatalf("the description must start with what the user cares about: %q", desc)
	}

	// An agent that follows the description can notify, under its own authenticated identity.
	run := func(cmd string) (string, bool) {
		t.Helper()
		_, resp := callMCP(sid, 50, "tools/call", map[string]any{"name": "mcp_exec", "arguments": map[string]any{"command": cmd}})
		res := resp["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
	}
	if out, isErr := run("/mcp/tools/notify --help"); isErr || !strings.Contains(out, "--source") {
		t.Fatalf("help: %s", out)
	}
	if out, isErr := run(`/mcp/tools/notify --source job-1 --kind blocked --text "A or B?"`); isErr || !strings.Contains(out, `"accepted"`) {
		t.Fatalf("notify: %s", out)
	}
	open, err := st.ListOpenAttentionItems(context.Background())
	if err != nil || len(open) != 1 || open[0].Event.Principal != "oauth:"+clientID || open[0].Event.Label != "job-1 (gemini-cli)" {
		t.Fatalf("open = %+v err=%v", open, err)
	}
	if out, isErr := run("cat /mcp/attention/open"); isErr || !strings.Contains(out, "A or B?") {
		t.Fatalf("list: %s", out)
	}
	if out, isErr := run("/mcp/tools/notify --kind blocked --text x"); !isErr || !strings.Contains(out, "--source") {
		t.Fatalf("missing source: %s", out)
	}

	// 6. Concurrent calls across two sessions to both workers -> verify ZERO cross-talk!
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tool := "/mcp/tools/flash"
			wantWorker := "esp-broker"
			if idx%2 == 1 {
				tool = "/mcp/tools/pi_run"
				wantWorker = "pi-sandbox"
			}
			tag := fmt.Sprintf("req-%d", idx)
			_, resp := callMCP(sid, 100+idx, "tools/call", map[string]any{
				"name":      "mcp_exec",
				"arguments": map[string]any{"command": fmt.Sprintf("%s --tag %s", tool, tag)},
			})
			if int(resp["id"].(float64)) != 100+idx {
				t.Errorf("jsonrpc id mismatch: got %v want %d", resp["id"], 100+idx)
			}
			content := resp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
			if !strings.Contains(content, "worker="+wantWorker) || !strings.Contains(content, "tag="+tag) {
				t.Errorf("cross-talk detected! got %q want worker=%s tag=%s", content, wantWorker, tag)
			}
		}(i)
	}
	wg.Wait()
}
