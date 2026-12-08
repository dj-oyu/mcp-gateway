package mcpclient_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

func TestStdioClient_ConcurrentDemuxZeroCrossTalk(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	// Simulated stdio MCP server that handles requests concurrently and replies out-of-order
	go func() {
		defer func() { _ = s2cW.Close() }()
		var writeMu sync.Mutex
		scanner := bufio.NewScanner(c2sR)
		for scanner.Scan() {
			var req struct {
				ID     *int64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil || req.ID == nil {
				continue
			}
			go func(id int64, method string, params json.RawMessage) {
				var result any
				switch method {
				case "initialize":
					result = map[string]any{"protocolVersion": "2025-03-26"}
				case "tools/list":
					result = map[string]any{
						"tools": []map[string]any{
							{"name": "get_instruction", "description": "ESP32-S3 PIE instruction"},
						},
					}
				case "resources/list":
					result = map[string]any{"resources": []any{}}
				case "tools/call":
					var p struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(params, &p)
					// Add staggered delay to force out-of-order responses
					if id%2 == 0 {
						time.Sleep(15 * time.Millisecond)
					}
					result = map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": fmt.Sprintf("inst=%v", p.Arguments["mnemonic"])},
						},
					}
				}
				raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
				writeMu.Lock()
				_, _ = s2cW.Write(append(raw, '\n'))
				writeMu.Unlock()
			}(*req.ID, req.Method, req.Params)
		}
	}()

	stdioCli := mcpclient.NewStdioFromPipes(c2sW, s2cR)
	defer func() { _ = stdioCli.Close() }()

	router := mcpclient.NewRouter(mcpclient.New(nil))
	router.RegisterStdio("esp32s3-hw", stdioCli)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	probeRes, err := router.Probe(ctx, "esp32s3-hw", "stdio://esp32s3-hw")
	if err != nil || len(probeRes.Tools) != 1 || probeRes.Tools[0].Name != "get_instruction" {
		t.Fatalf("stdio Probe failed: res=%+v err=%v", probeRes, err)
	}

	// Concurrent calls must return exact matching mnemonic (zero cross-talk)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mnem := fmt.Sprintf("EE.VLD.128.IP.%d", idx)
			res, err := router.CallTool(ctx, "stdio://esp32s3-hw", "get_instruction", map[string]any{"mnemonic": mnem})
			if err != nil {
				t.Errorf("CallTool(%s): %v", mnem, err)
				return
			}
			if res.Text != "inst="+mnem {
				t.Errorf("stdio cross-talk! got %q want %q", res.Text, "inst="+mnem)
			}
		}(i)
	}
	wg.Wait()
}

func TestClient_BackendAuthTokenAndImageContentPassThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cpk_secret_broker_key" {
			http.Error(w, `{"error":"authentication_required"}`, http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "captured screen"},
					{"type": "image", "data": "iVBORw0KGgo=", "mimeType": "image/png"},
				},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	cli := mcpclient.New(srv.Client())
	ctx := registry.WithBackendAuthToken(context.Background(), "cpk_secret_broker_key")

	res, err := cli.CallTool(ctx, srv.URL, "capture", nil)
	if err != nil {
		t.Fatalf("CallTool with auth_token failed: %v", err)
	}
	if len(res.Content) != 2 || res.Content[1].Type != "image" || res.Content[1].MimeType != "image/png" || res.Content[1].Data != "iVBORw0KGgo=" {
		t.Fatalf("expected image content preserved, got %+v", res.Content)
	}
}
