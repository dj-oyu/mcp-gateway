package mcpserver

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

type Server struct {
	vfs      *vfs.Executor
	box      *mailbox.Service
	mu       sync.RWMutex
	sessions map[string]struct{}
}

// boardHint follows vfs.Instructions where the board's tools are there too.
const boardHint = " `board` is what the user's AI agents share: look there for what is known already, and use `board_write` to leave what others, or you in a later run, will need."

// New makes the server of /mcp. Without box there is no board.
func New(exec *vfs.Executor, box *mailbox.Service) *Server {
	return &Server{
		vfs:      exec,
		box:      box,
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
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// boardClient returns the OAuth client of the caller, if it may use the board. It needs no name
// there: nobody has to register it first.
func (s *Server) boardClient(r *http.Request) (string, bool) {
	client, ok := strings.CutPrefix(attention.AgentFromContext(r.Context()), "oauth:")
	return client, ok && client != "" && s.box != nil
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
	client, hasBoard := s.boardClient(r)

	switch req.Method {
	case "initialize":
		instructions := vfs.Instructions
		if hasBoard {
			instructions += boardHint
		}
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
				"instructions": instructions,
			},
		})
	case "ping":
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})
	case "tools/list":
		tools := []any{map[string]any{
			"name":        "mcp_exec",
			"description": vfs.ToolDescription,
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
		}}
		if hasBoard {
			for _, tool := range mailbox.BoardTools {
				tools = append(tools, tool)
			}
		}
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": tools},
		})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		err := json.Unmarshal(req.Params, &params)
		if err == nil && hasBoard && slices.ContainsFunc(mailbox.BoardTools, func(t mailbox.Tool) bool { return t.Name == params.Name }) {
			text, err := s.box.CallBoard(r.Context(), client, params.Name, params.Arguments)
			if err != nil {
				text = err.Error()
			}
			writeRPC(w, http.StatusOK, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": text}},
					"isError": err != nil,
				},
			})
			return
		}
		var args struct {
			Command string `json:"command"`
			Stdin   string `json:"stdin"`
		}
		if err == nil && len(params.Arguments) > 0 {
			err = json.Unmarshal(params.Arguments, &args)
		}
		if err != nil || params.Name != "mcp_exec" {
			writeRPC(w, http.StatusOK, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "no such tool, or its arguments are not valid"},
			})
			return
		}
		execRes := s.vfs.Exec(r.Context(), sessionID, args.Command, args.Stdin)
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
