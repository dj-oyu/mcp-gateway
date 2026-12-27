package mcpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
	"github.com/dj-oyu/mcp-gateway/internal/mcpserver"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const issuer = "https://sbc.ts.net"

type agentsGateway struct {
	t    *testing.T
	box  *mailbox.Service
	mux  *http.ServeMux
	http *httptest.Server
	stop context.CancelFunc
}

func newAgentsGateway(t *testing.T, client *http.Client, peers ...mailbox.Peer) *agentsGateway {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var agents []oauth.MailboxAgent
	for i := range peers {
		peers[i].WakeEvery, peers[i].WakePerDay = time.Millisecond, 100
		agents = append(agents, oauth.MailboxAgent{Name: peers[i].Name})
	}
	g := &agentsGateway{t: t, mux: http.NewServeMux()}
	oauthSrv := oauth.NewServer(oauth.Config{
		IssuerURL: issuer, AllowedGoogleSub: "owner-sub", Store: st, OIDC: &stubOIDC{sub: "owner-sub"}, MailboxAgents: func() []oauth.MailboxAgent { return agents },
	})
	oauthSrv.RegisterRoutes(g.mux)
	g.box = mailbox.New(mailbox.Config{
		Store: st, Peers: peers, ClientName: "claude", TTL: time.Hour, Client: client,
		Limits: store.MailboxLimits{Lease: time.Minute, MaxReturns: mailbox.MaxReturns, PerConversation: 6, PerHour: 30, PerDay: 100, OpenPerPair: 5},
	})
	g.mux.Handle("/agents/mcp", mcpserver.NewAgentServer(g.box, issuer))
	g.http = httptest.NewServer(g.mux)
	t.Cleanup(g.http.Close)

	ctx, stop := context.WithCancel(context.Background())
	g.stop = stop
	ran, woken := make(chan struct{}), make(chan struct{})
	go func() { defer close(ran); g.box.Run(ctx) }()
	go func() { defer close(woken); g.box.RunWaker(ctx) }()
	t.Cleanup(func() { stop(); <-ran; <-woken })
	return g
}

// connect logs an app in as one of the agents, with the human's yes.
func (g *agentsGateway) connect(agent string) (token string) {
	g.t.Helper()
	const back, verifier = "https://chat.example.com/cb", "e2e-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	do := func(method, path, contentType, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		g.mux.ServeHTTP(rec, r)
		return rec
	}
	const form = "application/x-www-form-urlencoded"
	query := func(rec *httptest.ResponseRecorder, name string) string {
		u, _ := url.Parse(rec.Header().Get("Location") + strings.TrimPrefix(rec.Header().Get("Refresh"), "0;url="))
		return u.Query().Get(name)
	}
	var app struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(do("POST", "/agents/register", "application/json", `{"client_name":"ChatGPT","redirect_uris":["`+back+`"]}`).Body.Bytes(), &app)
	sum := sha256.Sum256([]byte(verifier))
	google := do("GET", "/agents/authorize?"+url.Values{
		"response_type": {"code"}, "client_id": {app.ClientID}, "redirect_uri": {back}, "resource": {issuer + "/agents/mcp"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode(), "", "")
	page := do("GET", "/oauth/google/callback?code=g&state="+url.QueryEscape(query(google, "state")), "", "")
	id := regexp.MustCompile(`name="id" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if id == nil {
		g.t.Fatalf("no question for the human: %s", page.Body)
	}
	yes := do("POST", "/oauth/consent", form, url.Values{"id": {id[1]}, "answer": {"allow"}, "agent": {agent}}.Encode(), page.Result().Cookies()...)
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	rec := do("POST", "/agents/token", form, url.Values{
		"grant_type": {"authorization_code"}, "code": {query(yes, "code")}, "client_id": {app.ClientID}, "redirect_uri": {back}, "code_verifier": {verifier},
	}.Encode())
	if _ = json.Unmarshal(rec.Body.Bytes(), &tok); tok.AccessToken == "" {
		g.t.Fatalf("no token: %s", rec.Body)
	}
	return tok.AccessToken
}

func (g *agentsGateway) key(agent string) string {
	g.t.Helper()
	key, err := g.box.IssueKey(context.Background(), agent)
	if err != nil {
		g.t.Fatal(err)
	}
	return key
}

func (g *agentsGateway) send(token, body string, header map[string]string) (*http.Response, error) {
	req, _ := http.NewRequest("POST", g.http.URL+"/agents/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return http.DefaultClient.Do(req)
}

type rpcAnswer struct {
	Result map[string]any
	Error  *struct {
		Code int
		Data map[string]any
	}
}

func (g *agentsGateway) rpc(token, body string, header map[string]string) (int, rpcAnswer, error) {
	resp, err := g.send(token, body, header)
	if err != nil {
		return 0, rpcAnswer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var a rpcAnswer
	return resp.StatusCode, a, json.Unmarshal(raw, &a)
}

func (g *agentsGateway) tool(token, name, args string) (string, error) {
	_, a, err := g.rpc(token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`, nil)
	if err != nil || a.Result == nil {
		return "", err
	}
	return a.Result["content"].([]any)[0].(map[string]any)["text"].(string), nil
}

var letterRe = regexp.MustCompile(`ltr_[0-9a-f]{16}`)

// Two agents that sleep until they are called: one over MCP Events after an OAuth login (OpenAI Dots),
// one over a start URL with its key (Grok Bot). Nobody checks the mailbox on a schedule.
func TestE2E_SleepingAgentsAreWokenAndAnswer(t *testing.T) {
	var g *agentsGateway
	var dots, grok string // what each one uses to get in
	work := func(token, words string) {
		got, err := g.tool(token, "wait", `{}`)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err = g.tool(token, "reply", `{"id":"`+letterRe.FindString(got)+`","outcome":"done","body":"`+words+`"}`); err != nil {
			t.Error(err)
		}
	}
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case r.URL.Path == "/hook" && body["type"] == "verification":
			_ = json.NewEncoder(w).Encode(map[string]any{"challenge": body["challenge"]})
		case r.URL.Path == "/hook" && body["name"] == "letter.received":
			go work(dots, "dots did it")
		case r.URL.Path == "/routine" && r.Header.Get("Authorization") == "Bearer routine-key":
			go work(grok, "grok did it")
		default:
			t.Errorf("unexpected call %s %v", r.URL.Path, body)
		}
	}))
	defer service.Close()
	g = newAgentsGateway(t, service.Client(),
		mailbox.Peer{Name: "dots", Delivery: mailbox.DeliveryEvents},
		mailbox.Peer{Name: "grok", Delivery: mailbox.DeliveryPost, WakeURL: service.URL + "/routine", WakeKey: "routine-key"})
	dots, grok = g.connect("dots"), g.key("grok")

	subscribe := `{"jsonrpc":"2.0","id":2,"method":"events/subscribe","params":{"name":"letter.received","arguments":{},"cursor":null,` +
		`"delivery":{"mode":"webhook","url":"` + service.URL + `/hook","secret":"whsec_` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32)) + `"}}}`
	if _, a, err := g.rpc(dots, subscribe, nil); err != nil || a.Error == nil || a.Error.Code != -32024 || a.Error.Data["reason"] != "callback_not_allowed" {
		t.Fatalf("before the human allowed the host: %+v %v", a, err)
	}
	if err := g.box.SetCallbackHost(context.Background(), "dots", strings.TrimPrefix(service.URL, "https://"), true); err != nil {
		t.Fatal(err)
	}
	if _, a, err := g.rpc(dots, subscribe, nil); err != nil || a.Error != nil || a.Result["resultType"] != "complete" || a.Result["refreshBefore"] == nil {
		t.Fatalf("subscribe: %+v %v", a, err)
	}

	for _, agent := range []string{"dots", "grok"} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		sent, err := g.box.Call(ctx, "claude", "send", json.RawMessage(`{"to":"`+agent+`","subject":"s","body":"do it"}`))
		if err != nil {
			t.Fatal(err)
		}
		got, err := g.box.Call(ctx, "claude", "wait", json.RawMessage(`{"id":"`+letterRe.FindString(sent)+`","timeout_sec":15}`))
		if err != nil || !strings.Contains(got, agent+" did it") {
			t.Fatalf("%s: %s %v", agent, got, err)
		}
	}
}

func modern(method, name string) map[string]string {
	return map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": method, "Mcp-Name": name}
}

func TestAgents_BothProtocolVersions(t *testing.T) {
	g := newAgentsGateway(t, nil, mailbox.Peer{Name: "muse"})
	key := g.key("muse")
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	call := func(body string, h map[string]string) (int, rpcAnswer) {
		t.Helper()
		status, a, err := g.rpc(key, body, h)
		if err != nil {
			t.Fatal(body, err)
		}
		return status, a
	}
	req := func(method, params string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + params + `}}`
	}

	_, a := call(req("initialize", `"protocolVersion":"2025-03-26"`), nil)
	caps := a.Result["capabilities"].(map[string]any)
	if a.Result["protocolVersion"] != "2025-03-26" || caps["events"] == nil || caps["extensions"].(map[string]any)["io.modelcontextprotocol/events"] == nil {
		t.Fatal(a.Result)
	}
	_, a = call(req("server/discover", meta), modern("server/discover", ""))
	if a.Result["resultType"] != "complete" || a.Result["supportedVersions"].([]any)[0] != "2026-07-28" || a.Result["capabilities"].(map[string]any)["events"] == nil {
		t.Fatal(a.Result)
	}
	if _, a = call(req("tools/list", ""), map[string]string{"MCP-Protocol-Version": "2025-03-26"}); len(a.Result["tools"].([]any)) != 6 || a.Result["resultType"] != nil {
		t.Fatal(a.Result)
	}
	for _, v := range a.Result["tools"].([]any) { // an unattended client runs only what is marked as reading
		tool := v.(map[string]any)
		hints := tool["annotations"].(map[string]any)
		name := tool["name"].(string)
		if hints["readOnlyHint"] != (name == "show" || name == "board") || hints["destructiveHint"] != false || hints["openWorldHint"] != false {
			t.Fatal(name, hints)
		}
	}
	if _, a = call(req("tools/call", `"name":"show","arguments":{},`+meta), modern("tools/call", "=?base64?c2hvdw==?=")); a.Result["isError"] != false || a.Result["resultType"] != "complete" {
		t.Fatal(a)
	}
	for _, h := range []map[string]string{nil, modern("events/list", "")} {
		body := req("events/list", "")
		if h != nil {
			body = req("events/list", meta)
		}
		_, a = call(body, h)
		evs := a.Result["events"].([]any)
		if len(evs) != 2 || a.Result["resultType"] != "complete" || strings.Contains(string(mustJSON(evs)), "webhook") {
			t.Fatal(a.Result) // muse has no permission for webhooks
		}
	}

	for _, c := range []struct {
		body         string
		h            map[string]string
		status, code int
	}{
		{req("tools/list", meta), nil, 400, -32020},
		{req("tools/list", meta), modern("tools/call", ""), 400, -32020},
		{req("tools/call", `"name":"show",`+meta), modern("tools/call", "wait"), 400, -32020},
		{req("events/poll", `"name":"letter.received",`+meta), modern("events/poll", "letter.replied"), 400, -32020},
		{req("tools/list", ""), modern("tools/list", ""), 400, -32020},
		{req("tools/list", strings.ReplaceAll(meta, "2026-07-28", "2099-01-01")), map[string]string{"MCP-Protocol-Version": "2099-01-01"}, 400, -32022},
		{req("resources/list", meta), modern("resources/list", ""), 404, -32601},
		{req("resources/list", ""), nil, 200, -32601},
		{req("events/poll", `"name":"nope"`), nil, 200, -32023},
	} {
		if status, a := call(c.body, c.h); status != c.status || a.Error == nil || a.Error.Code != c.code {
			t.Errorf("%s = %d %+v, want %d %d", c.body, status, a.Error, c.status, c.code)
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestAgents_Stream(t *testing.T) {
	g := newAgentsGateway(t, nil, mailbox.Peer{Name: "muse"})
	key := g.key("muse")
	resp, err := g.send(key, `{"jsonrpc":"2.0","id":"s1","method":"events/stream","params":{"name":"letter.received","arguments":{},"cursor":null}}`, nil)
	if err != nil || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(resp, err)
	}
	defer func() { _ = resp.Body.Close() }()
	lines := bufio.NewScanner(resp.Body)
	next := func() map[string]any {
		t.Helper()
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var m map[string]any
				if err := json.Unmarshal([]byte(data), &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
		}
		t.Fatal("the stream ended", lines.Err())
		return nil
	}
	params := func(m map[string]any, method string) map[string]any {
		t.Helper()
		p, _ := m["params"].(map[string]any)
		if m["method"] != "notifications/events/"+method || p["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"] != "s1" {
			t.Fatalf("%v, want %s", m, method)
		}
		return p
	}
	if p := params(next(), "active"); p["cursor"] != "0" || p["truncated"] != false {
		t.Fatal(p)
	}
	for _, cursor := range []string{"1", "2"} {
		if _, err := g.box.Call(context.Background(), "claude", "send", json.RawMessage(`{"to":"muse","subject":"PRIVATE`+cursor+`","body":"PRIVATE"}`)); err != nil {
			t.Fatal(err)
		}
		if p := params(next(), "event"); p["cursor"] != cursor || p["name"] != "letter.received" || strings.Contains(string(mustJSON(p)), "PRIVATE") {
			t.Fatal(p)
		}
	}
	g.stop() // the gateway shuts down
	if m := next(); m["id"] != "s1" || m["result"].(map[string]any)["resultType"] != "complete" {
		t.Fatal(m)
	}

	resp, err = g.send(key, `{"jsonrpc":"2.0","id":"s2","method":"events/stream","params":{"name":"nope"}}`, nil)
	if err != nil || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatal("a wrong subscription must get a plain error", err)
	}
	_ = resp.Body.Close()
}
