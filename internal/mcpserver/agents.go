package mcpserver

import (
	"encoding/json"
	"net/http"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
)

// AgentServer is the entrance for agents that must reach nothing but their mailbox. It has its own
// list of tools and no way to the /mcp filesystem.
type AgentServer struct {
	box       *mailbox.Service
	challenge string // WWW-Authenticate, which leads an OAuth client to the login
}

func NewAgentServer(box *mailbox.Service, issuer string) *AgentServer {
	return &AgentServer{box: box, challenge: oauth.MailboxChallenge(issuer)}
}

func (s *AgentServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.box.Authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", s.challenge)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete: // sessions carry no state here
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128*1024)).Decode(&req); err != nil {
		writeRPC(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      map[string]any  `json:"_meta"`
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil {
		resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
		writeRPC(w, http.StatusOK, resp)
		return
	}
	version, _ := params.Meta[metaVersion].(string)
	modern := req.Method != "initialize" && (version != "" || r.Header.Get("MCP-Protocol-Version") >= modernVersion)
	if modern {
		if resp.Error = checkModern(r.Header, req.Method, params.Name, version); resp.Error != nil {
			writeRPC(w, http.StatusBadRequest, resp)
			return
		}
	}

	status := http.StatusOK
	result := map[string]any{}
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", newSessionID())
		result["protocolVersion"] = "2025-03-26"
		result["capabilities"] = capabilities
		result["serverInfo"] = serverInfo
		result["instructions"] = mailbox.Instructions
	case "server/discover":
		result["supportedVersions"] = []string{modernVersion}
		result["capabilities"] = capabilities
		result["instructions"] = mailbox.Instructions
		result["ttlMs"], result["cacheScope"] = listTTL.Milliseconds(), "private"
	case "ping":
	case "tools/list":
		result["tools"] = mailbox.Tools
		if modern {
			result["ttlMs"], result["cacheScope"] = listTTL.Milliseconds(), "private"
		}
	case "tools/call":
		if params.Name == "" {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			break
		}
		text, err := s.box.Call(r.Context(), caller.Agent, params.Name, params.Arguments)
		if err != nil {
			text = err.Error()
		}
		result["content"] = []map[string]any{{"type": "text", "text": text}}
		result["isError"] = err != nil
	case "events/list", "events/poll", "events/stream", "events/subscribe", "events/unsubscribe":
		var done bool
		if result, resp.Error, done = s.events(w, r, caller, req); done {
			return
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found"}
		if modern {
			status = http.StatusNotFound
		}
	}
	if resp.Error == nil {
		if modern {
			result["resultType"] = "complete"
			result["_meta"] = map[string]any{metaPrefix + "serverInfo": serverInfo}
		}
		resp.Result = result
	}
	writeRPC(w, status, resp)
}
