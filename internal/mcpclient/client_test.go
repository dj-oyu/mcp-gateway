package mcpclient_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
)

func mockMCPBackend(t *testing.T, useSSE bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "backend-sess-42")
			result = map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock-backend", "version": "1.0"},
			}
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "backend-sess-42" {
				http.Error(w, "missing session id", http.StatusBadRequest)
				return
			}
			result = map[string]any{
				"tools": []map[string]any{
					{
						"name":        "flash",
						"description": "Flash firmware to M5Stack",
						"inputSchema": map[string]any{"type": "object"},
					},
				},
			}
		case "resources/list":
			result = map[string]any{
				"resources": []map[string]any{
					{"uri": "esp://board/status", "name": "board/status"},
				},
			}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": fmt.Sprintf("called %s with port=%v", p.Name, p.Arguments["port"])},
				},
				"isError": false,
			}
		case "resources/read":
			result = map[string]any{
				"contents": []map[string]any{
					{"uri": "esp://board/status", "text": "board=cardputer state=ready"},
				},
			}
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
			return
		}

		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		}
		raw, _ := json.Marshal(resp)
		if useSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
}

func TestClient_ProbeAndCallTool_JSONAndSSE(t *testing.T) {
	for _, useSSE := range []bool{false, true} {
		name := "JSON"
		if useSSE {
			name = "SSE"
		}
		t.Run(name, func(t *testing.T) {
			srv := mockMCPBackend(t, useSSE)
			defer srv.Close()

			cli := mcpclient.New(srv.Client())
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			probeRes, err := cli.Probe(ctx, "esp-broker", srv.URL)
			if err != nil {
				t.Fatalf("Probe failed: %v", err)
			}
			if len(probeRes.Tools) != 1 || probeRes.Tools[0].Name != "flash" {
				t.Fatalf("unexpected tools: %+v", probeRes.Tools)
			}
			if len(probeRes.Resources) != 1 || probeRes.Resources[0].URI != "esp://board/status" {
				t.Fatalf("unexpected resources: %+v", probeRes.Resources)
			}

			callRes, err := cli.CallTool(ctx, srv.URL, "flash", map[string]any{"port": "COM5"})
			if err != nil {
				t.Fatalf("CallTool failed: %v", err)
			}
			if callRes.IsError || callRes.Text != "called flash with port=COM5" {
				t.Fatalf("unexpected CallTool result: %+v", callRes)
			}

			resText, err := cli.ReadResource(ctx, srv.URL, "esp://board/status")
			if err != nil {
				t.Fatalf("ReadResource failed: %v", err)
			}
			if resText != "board=cardputer state=ready" {
				t.Fatalf("unexpected ReadResource text: %q", resText)
			}
		})
	}
}
