package mcpserver

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

type Server struct {
	vfs      *vfs.Executor
	mu       sync.RWMutex
	sessions map[string]struct{}
}

func New(exec *vfs.Executor) *Server {
	return &Server{
		vfs:      exec,
		sessions: make(map[string]struct{}),
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		sid := r.Header.Get("Mcp-Session-Id")
		if sid != "" {
			s.mu.Lock()
			delete(s.sessions, sid)
			s.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
		s.handlePost(w, r)
		return
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024)).Decode(&req); err != nil {
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return
	}

	// JSON-RPC notifications have no id
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	sessionID := r.Header.Get("Mcp-Session-Id")

	switch req.Method {
	case "initialize":
		newSID := newSessionID()
		s.mu.Lock()
		s.sessions[newSID] = struct{}{}
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", newSID)
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "mcp-gateway",
					"version": "0.1.0",
				},
			},
		})
	case "ping":
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})
	case "tools/list":
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": []map[string]any{
					{
						"name":        "mcp_exec",
						"description": "Execute Unix-like discovery and tool invocation commands against the virtual /mcp filesystem (ls, grep, find, cat, head, tail, /mcp/tools/<name>, wait, kill, pipes |).",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"command": map[string]any{
									"type":        "string",
									"description": "Command line to execute in /mcp space (e.g. 'ls /mcp/tools', 'grep -i flash /mcp/tools', '/mcp/tools/build --help')",
								},
								"stdin": map[string]any{
									"type":        "string",
									"description": "Optional standard input passed to the first command in the pipeline",
								},
							},
							"required": []string{"command"},
						},
					},
				},
			},
		})
	case "tools/call":
		var params struct {
			Name      string `json:"name"`
			Arguments struct {
				Command string `json:"command"`
				Stdin   string `json:"stdin"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name != "mcp_exec" {
			writeRPC(w, http.StatusOK, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "only tool 'mcp_exec' is exposed"},
			})
			return
		}
		execRes := s.vfs.Exec(r.Context(), sessionID, params.Arguments.Command, params.Arguments.Stdin)
		isErr := execRes.ExitCode != 0
		var content any
		if !isErr && len(execRes.Content) > 0 {
			content = execRes.Content
		} else {
			text := execRes.Stdout
			if isErr {
				text = execRes.Stderr
				if text == "" {
					text = "command failed"
				}
			}
			content = []map[string]any{
				{"type": "text", "text": text},
			}
		}
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": content,
				"isError": isErr,
			},
		})
	default:
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		})
	}
}

func newSessionID() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeRPC(w http.ResponseWriter, status int, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}
