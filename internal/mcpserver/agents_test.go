package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/mcpserver"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

// Both entrances together: Claude over OAuth at /mcp, the other agent with its key at /agents/mcp.
func TestE2E_LettersBetweenAgents(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "e2e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	oauthSrv := oauth.NewServer(oauth.Config{
		IssuerURL: "https://sbc.ts.net", AllowedGoogleSub: "owner-sub", Store: st, OIDC: &stubOIDC{sub: "owner-sub"},
	})
	cli := mcpclient.New(http.DefaultClient)
	exec := vfs.New(registry.New(registry.Config{Prober: cli}), dispatcher.New(cli, time.Hour), cli)
	exec.MountAttention(attention.New(attention.Config{Store: st}))
	box := mailbox.New(mailbox.Config{
		Store: st, Peers: []mailbox.Peer{{Name: "muse"}}, ClientName: "claude", TTL: time.Hour,
		Limits: store.MailboxLimits{Lease: time.Minute, MaxReturns: mailbox.MaxReturns, PerConversation: 6, PerHour: 30, PerDay: 100, OpenPerPair: 5},
	})
	exec.MountMailbox(box)
	mux := http.NewServeMux()
	oauthSrv.RegisterRoutes(mux)
	mux.Handle("/mcp", oauthSrv.RequireBearer(attention.IdentifyAgent(oauth.ClientIDFromContext, mcpserver.New(exec, box))))
	mux.Handle("/agents/mcp", mcpserver.NewAgentServer(box, "https://sbc.ts.net"))

	key, err := box.IssueKey(ctx, "muse")
	if err != nil {
		t.Fatal(err)
	}
	_, claude := oauthLogin(t, mux, "Claude")
	geminiClient, gemini := oauthLogin(t, mux, "gemini-cli")

	send := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	rpc := func(path, token, method string, params any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
		rec := send("POST", path, token, string(raw))
		var out map[string]any
		if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&out); err != nil || rec.Code != http.StatusOK || out["id"] != 7.0 {
			t.Fatalf("%s %s = %d %s", path, method, rec.Code, rec.Body)
		}
		return out
	}
	text := func(out map[string]any, wantErr bool) string {
		t.Helper()
		res, _ := out["result"].(map[string]any)
		if res == nil || res["isError"] != wantErr {
			t.Fatalf("result = %v", out)
		}
		return res["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	claudeRuns := func(cmd string) string {
		t.Helper()
		return text(rpc("/mcp", claude, "tools/call", map[string]any{"name": "mcp_exec", "arguments": map[string]any{"command": cmd}}), false)
	}

	// Neither key opens the other entrance.
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, c := range []struct{ path, token string }{{"/mcp", key}, {"/agents/mcp", claude}, {"/agents/mcp", ""}, {"/agents/mcp", "mga_x"}} {
		for _, method := range []string{"POST", "GET", "DELETE"} {
			rec := send(method, c.path, c.token, list)
			if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "tools") || rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatalf("%s %s with a wrong key = %d %s", method, c.path, rec.Code, rec.Body)
			}
		}
	}

	init := rpc("/agents/mcp", key, "initialize", map[string]any{})["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || strings.Contains(init["instructions"].(string), "/mcp/tools") {
		t.Fatalf("initialize = %v", init)
	}
	if rec := send("POST", "/agents/mcp", key, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("notification = %d", rec.Code)
	}
	names := ""
	for _, tool := range rpc("/agents/mcp", key, "tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
		m := tool.(map[string]any)
		names += m["name"].(string) + " "
		if m["inputSchema"].(map[string]any)["type"] != "object" {
			t.Fatalf("schema of %v", m["name"])
		}
	}
	if names != "send wait reply show board board_write " {
		t.Fatalf("tools = %s", names)
	}
	refused := text(rpc("/agents/mcp", key, "tools/call", map[string]any{"name": "mcp_exec", "arguments": map[string]any{"command": "ls /mcp"}}), true)
	if strings.Contains(refused, "attention") {
		t.Fatalf("the agent reached the filesystem: %s", refused)
	}
	for body, want := range map[string]string{`{`: "-32700", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`: "-32601", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":[]}`: "-32602"} {
		if rec := send("POST", "/agents/mcp", key, body); !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s = %s", body, rec.Body)
		}
	}
	if rec := send("GET", "/agents/mcp", key, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}

	// The round trip.
	id := regexp.MustCompile(`ltr_[0-9a-f]{16}`).FindString(claudeRuns(`/mcp/tools/agent send --to muse --subject 日付 --body "今日の日付を返して"`))
	got := text(rpc("/agents/mcp", key, "tools/call", map[string]any{"name": "wait"}), false)
	if id == "" || !strings.Contains(got, id) || !strings.Contains(got, "今日の日付を返して") {
		t.Fatalf("id = %q, got %s", id, got)
	}
	text(rpc("/agents/mcp", key, "tools/call", map[string]any{"name": "reply", "arguments": map[string]any{"id": id, "body": "2026-12-26"}}), false)
	if out := claudeRuns("/mcp/tools/agent wait --id " + id); !strings.Contains(out, "2026-12-26") {
		t.Fatalf("reply = %s", out)
	}

	// Every connection of /mcp has the board, and signs with a name of its own choice.
	tools := ""
	for _, tool := range rpc("/mcp", gemini, "tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
		m := tool.(map[string]any)
		tools += m["name"].(string) + " "
		if hints, _ := m["annotations"].(map[string]any); m["name"] == "board" && hints["readOnlyHint"] != true || m["name"] == "board_write" && hints["readOnlyHint"] != false {
			t.Fatalf("%v", m)
		}
	}
	if tools != "mcp_exec board board_write " {
		t.Fatalf("tools of /mcp = %s", tools)
	}
	if in := rpc("/mcp", gemini, "initialize", map[string]any{})["result"].(map[string]any)["instructions"].(string); !strings.HasPrefix(in, vfs.Instructions) || !strings.Contains(in, "`board`") {
		t.Fatal(in)
	}
	post := func(token string, args map[string]any, wantErr bool) string {
		t.Helper()
		return text(rpc("/mcp", token, "tools/call", map[string]any{"name": "board_write", "arguments": args}), wantErr)
	}
	wrote := post(gemini, map[string]any{"name": "muse", "title": "Gemini の作業メモ", "body": "一回目"}, false)
	memo := regexp.MustCompile(`brd_[0-9a-f]{16}`).FindString(wrote)
	if !strings.Contains(wrote, `"author": "muse（自称）"`) || !strings.Contains(wrote, `"name_type": "self"`) || strings.Contains(wrote, geminiClient) {
		t.Fatal(wrote)
	}
	post(gemini, map[string]any{"title": "x", "body": "y"}, true)
	post(gemini, map[string]any{"name": "Gemini", "name_type": "registered", "title": "x", "body": "y"}, true)
	mine := text(rpc("/mcp", gemini, "tools/call", map[string]any{"name": "board"}), false)
	others := text(rpc("/mcp", claude, "tools/call", map[string]any{"name": "board", "arguments": map[string]any{"id": memo}}), false)
	muse := text(rpc("/agents/mcp", key, "tools/call", map[string]any{"name": "board", "arguments": map[string]any{"id": memo}}), false)
	if !strings.Contains(mine, `"by_this_connection": true`) || strings.Contains(others+muse, "by_this_connection") {
		t.Fatal(mine, others, muse)
	}
	for _, seen := range []string{mine, others, muse, claudeRuns("/mcp/tools/agent board --id " + memo)} {
		if !strings.Contains(seen, `"author": "muse（自称）"`) || !strings.Contains(seen, `"name_type": "self"`) || strings.Contains(seen, geminiClient) {
			t.Fatal(seen)
		}
	}
	// Claude's own name stays where it was, and only there.
	if out := claudeRuns(`/mcp/tools/agent board_write --id ` + memo + ` --version 1 --body 直した`); strings.Contains(out, "self") {
		t.Fatal(out)
	}
	if out := post(claude, map[string]any{"name": "claude", "id": memo, "version": 2, "body": "また直した"}, false); !strings.Contains(out, "claude（自称）") {
		t.Fatal(out)
	}
	last := text(rpc("/agents/mcp", key, "tools/call", map[string]any{"name": "board", "arguments": map[string]any{"id": memo}}), false)
	if n := strings.Count(last, `"name_type": "self"`); n != 3 || !strings.Contains(last, `"author": "claude",`) { // the post, and versions 3 and 1
		t.Fatal(n, last)
	}
	// A small change, through each of the three doors.
	post(gemini, map[string]any{"name": "Gemini", "id": memo, "old": "また", "new": "もう一度"}, false)
	claudeRuns(`/mcp/tools/agent board_write --id ` + memo + ` --append "- Claude"`)
	text(rpc("/agents/mcp", key, "tools/call", map[string]any{"name": "board_write", "arguments": map[string]any{"id": memo, "append": "- Muse"}}), false)
	if last := claudeRuns("/mcp/tools/agent board --id " + memo); !strings.Contains(last, `もう一度直した\n- Claude\n- Muse"`) {
		t.Fatal(last)
	}
	for _, name := range []string{"send", "wait", "reply", "show"} {
		if out := rpc("/mcp", gemini, "tools/call", map[string]any{"name": name}); out["error"] == nil {
			t.Fatalf("%s is open on /mcp: %v", name, out)
		}
	}

	// Another client of the same owner does not even see the tool.
	out := rpc("/mcp", gemini, "tools/call", map[string]any{"name": "mcp_exec", "arguments": map[string]any{"command": "/mcp/tools/agent show"}})
	if msg := text(out, true); !strings.Contains(msg, "tool not found") {
		t.Fatalf("gemini-cli got %s", msg)
	}

	keys, _ := box.Keys(ctx)
	if err := box.RevokeKey(ctx, keys[0].KeyID); err != nil {
		t.Fatal(err)
	}
	if rec := send("POST", "/agents/mcp", key, list); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key = %d", rec.Code)
	}
}
