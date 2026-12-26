package mcpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
)

// The entrance for agents speaks two generations of MCP at one address: "initialize" with 2025-03-26,
// and 2026-07-28, where each request names its version. MCP Events works in both.
//
// The Origin header is not checked here: a web page has no way to make a browser add the bearer token.

const (
	modernVersion = "2026-07-28"
	metaPrefix    = "io.modelcontextprotocol/"
	metaVersion   = metaPrefix + "protocolVersion"
	listTTL       = 10 * time.Minute
	writeTimeout  = 30 * time.Second // of one notification of a stream
)

var (
	serverInfo   = map[string]any{"name": "mcp-gateway-mailbox", "version": "0.2.0"}
	eventsOption = map[string]any{"listChanged": false}
	capabilities = map[string]any{
		"tools":      map[string]any{},
		"events":     eventsOption, // how clients of the first drafts look for it
		"extensions": map[string]any{metaPrefix + "events": eventsOption},
	}
)

// checkModern compares the headers of a 2026-07-28 request with its body.
func checkModern(h http.Header, method, name, version string) *rpcError {
	if got := h.Get("MCP-Protocol-Version"); got != version {
		return &rpcError{Code: -32020, Message: "MCP-Protocol-Version does not match the request"}
	}
	if version != modernVersion {
		return &rpcError{Code: -32022, Message: "Unsupported protocol version", Data: map[string]any{
			"supported": []string{modernVersion}, "requested": version,
		}}
	}
	if h.Get("Mcp-Method") != method {
		return &rpcError{Code: -32020, Message: "Mcp-Method does not match the request"}
	}
	switch method {
	case "tools/call", "events/poll", "events/stream", "events/subscribe", "events/unsubscribe":
		if headerValue(h.Get("Mcp-Name")) != name {
			return &rpcError{Code: -32020, Message: "Mcp-Name does not match the request"}
		}
	}
	return nil
}

// headerValue undoes the encoding of values that a header cannot carry.
func headerValue(v string) string {
	if b64, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if b64, ok = strings.CutSuffix(b64, "?="); ok {
			if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
				return string(raw)
			}
		}
	}
	return v
}

// events answers the methods of MCP Events. done means that a stream was the answer.
func (s *AgentServer) events(w http.ResponseWriter, r *http.Request, c mailbox.Caller, req rpcRequest) (result map[string]any, _ *rpcError, done bool) {
	if req.Method == "events/list" {
		return map[string]any{"resultType": "complete", "events": s.box.EventTypes(c.Agent)}, nil, false
	}
	var p mailbox.EventParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}, false
	}
	var e *mailbox.EventError
	switch req.Method {
	case "events/poll":
		result, e = s.box.PollEvents(r.Context(), c.Agent, p)
	case "events/subscribe":
		result, e = s.box.Subscribe(r.Context(), c, p)
	case "events/unsubscribe":
		result, e = map[string]any{}, s.box.Unsubscribe(r.Context(), c, p)
	case "events/stream":
		if e = s.stream(w, r, c, req.ID, p); e == nil {
			return nil, nil, true
		}
	}
	if e != nil {
		err := &rpcError{Code: e.Code, Message: e.Message}
		if e.Data != nil {
			err.Data = e.Data
		}
		return nil, err, false
	}
	result["resultType"] = "complete"
	return result, nil, false
}

func (s *AgentServer) stream(w http.ResponseWriter, r *http.Request, c mailbox.Caller, id json.RawMessage, p mailbox.EventParams) *mailbox.EventError {
	rc := http.NewResponseController(w)
	meta := map[string]any{metaPrefix + "subscriptionId": id}
	write := func(msg any) error {
		var buf bytes.Buffer
		buf.WriteString("data: ")
		if err := json.NewEncoder(&buf).Encode(msg); err != nil { // ends with a newline
			return err
		}
		buf.WriteByte('\n')
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		return rc.Flush()
	}
	opened := false
	if e := s.box.StreamEvents(r.Context(), c, p, func(method string, params map[string]any) error {
		if !opened {
			opened = true
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Accel-Buffering", "no")
		}
		params["_meta"] = meta
		return write(map[string]any{"jsonrpc": "2.0", "method": "notifications/events/" + method, "params": params})
	}); e != nil {
		return e
	}
	if r.Context().Err() == nil {
		_ = write(rpcResponse{JSONRPC: "2.0", ID: id, Result: map[string]any{"resultType": "complete", "_meta": meta}})
	}
	return nil
}
