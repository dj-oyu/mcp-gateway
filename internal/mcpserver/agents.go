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

	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", newSessionID())
		resp.Result = map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mcp-gateway-mailbox", "version": "0.1.0"},
			"instructions":    mailbox.Instructions,
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mailbox.Tools}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			break
		}
		text, err := s.box.Call(r.Context(), caller.Agent, params.Name, params.Arguments)
		if err != nil {
			text = err.Error()
		}
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": err != nil,
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found"}
	}
	writeRPC(w, http.StatusOK, resp)
}
