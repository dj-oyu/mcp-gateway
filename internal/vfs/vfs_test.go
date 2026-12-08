package vfs_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

type stubProber struct {
	results map[string]registry.ProbeResult
}

func (s *stubProber) Probe(_ context.Context, _, url string) (registry.ProbeResult, error) {
	return s.results[url], nil
}

type stubBackend struct{}

func (s *stubBackend) CallTool(_ context.Context, _ string, toolName string, args map[string]any) (mcpclient.ToolCallResult, error) {
	raw, _ := json.Marshal(args)
	return mcpclient.ToolCallResult{Text: toolName + ":" + string(raw)}, nil
}

func (s *stubBackend) ReadResource(_ context.Context, _ string, uri string) (string, error) {
	return "resource-body:" + uri, nil
}

func newTestVFS(t *testing.T) *vfs.Executor {
	t.Helper()
	prober := &stubProber{
		results: map[string]registry.ProbeResult{
			"http://esp": {
				Tools: []registry.ToolDef{
					{Name: "flash", Description: "Flash firmware to M5Stack", InputSchema: json.RawMessage(`{"type":"object","properties":{"port":{"type":"string"}}}`)},
					{Name: "status", Description: "ESP board status"},
				},
				Resources: []registry.ResourceDef{
					{URI: "esp://board/info", Name: "board-info.md"},
				},
			},
			"http://pi": {
				Tools: []registry.ToolDef{
					{Name: "pi_run", Description: "Run coding agent in wslc"},
					{Name: "status", Description: "Pi worker status"},
				},
			},
		},
	}
	reg := registry.New(registry.Config{Prober: prober})
	_ = reg.RegisterOrHeartbeat(registry.RegisterRequest{Name: "esp-broker", URL: "http://esp", TTLSec: 60})
	_ = reg.RegisterOrHeartbeat(registry.RegisterRequest{Name: "pi-sandbox", URL: "http://pi", TTLSec: 60})

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.ResolveTool("pi_run"); ok {
			if _, ok2 := reg.ResolveTool("flash"); ok2 {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}

	backend := &stubBackend{}
	disp := dispatcher.New(backend, time.Hour)
	return vfs.New(reg, disp, backend)
}

func TestVFS_DiscoveryPipesAndToolInvocation(t *testing.T) {
	exec := newTestVFS(t)
	ctx := context.Background()

	// 1. ls /mcp/tools (status collides -> qualified)
	res := exec.Exec(ctx, "sess-1", "ls /mcp/tools", "")
	if res.ExitCode != 0 {
		t.Fatalf("ls /mcp/tools failed: %+v", res)
	}
	for _, want := range []string{"esp-broker:status", "flash", "pi-sandbox:status", "pi_run"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("expected %q in ls /mcp/tools output:\n%s", want, res.Stdout)
		}
	}

	// 2. Pipeline: ls /mcp/tools | grep -i status | head -n 1
	res = exec.Exec(ctx, "sess-1", "ls /mcp/tools | grep -i status | head -n 1", "")
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "esp-broker:status" {
		t.Fatalf("unexpected pipeline output: %+v", res)
	}

	// 3. grep -i -r across /mcp/tools (replaces dedicated mcp_search)
	res = exec.Exec(ctx, "sess-1", "grep -i -r M5Stack /mcp/tools", "")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "/mcp/tools/flash") {
		t.Fatalf("expected /mcp/tools/flash from grep -r, got: %+v", res)
	}

	// 4. find /mcp/resources -name "*.md"
	res = exec.Exec(ctx, "sess-1", `find /mcp/resources -name "*.md"`, "")
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "/mcp/resources/board-info.md" {
		t.Fatalf("unexpected find output: %+v", res)
	}

	// 5. cat /mcp/resources/board-info.md
	res = exec.Exec(ctx, "sess-1", "cat /mcp/resources/board-info.md", "")
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "resource-body:esp://board/info" {
		t.Fatalf("unexpected cat resource output: %+v", res)
	}

	// 6. Tool --help
	res = exec.Exec(ctx, "sess-1", "/mcp/tools/flash --help", "")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "Flash firmware to M5Stack") || !strings.Contains(res.Stdout, `"port"`) {
		t.Fatalf("unexpected --help output: %+v", res)
	}

	// 7. Tool invocation with --key val and --json
	res = exec.Exec(ctx, "sess-1", `/mcp/tools/flash --port COM5`, "")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, `"port":"COM5"`) {
		t.Fatalf("unexpected tool invoke output: %+v", res)
	}

	// 8. Async tool invocation + wait
	res = exec.Exec(ctx, "sess-1", `/mcp/tools/pi_run --json '{"prompt":"fix tests"}' --async`, "")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "job-") {
		t.Fatalf("expected job_id from --async, got: %+v", res)
	}
	var jobResp struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal([]byte(res.Stdout), &jobResp)
	if jobResp.JobID == "" {
		t.Fatalf("missing job_id in %s", res.Stdout)
	}
	waitRes := exec.Exec(ctx, "sess-1", "wait "+jobResp.JobID+" --timeout 5s", "")
	if waitRes.ExitCode != 0 || !strings.Contains(waitRes.Stdout, `"Completed"`) {
		t.Fatalf("unexpected wait output: %+v", waitRes)
	}
}

func TestVFS_SecurityGuards(t *testing.T) {
	exec := newTestVFS(t)
	ctx := context.Background()

	// Path traversal blocked
	res := exec.Exec(ctx, "sess-1", "cat /mcp/../../etc/passwd", "")
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code for path traversal, got: %+v", res)
	}

	// Shell metacharacters blocked
	for _, cmd := range []string{"ls /mcp; id", "ls $(whoami)", "ls /mcp && echo hi", "cat /mcp/status > /tmp/x"} {
		r := exec.Exec(ctx, "sess-1", cmd, "")
		if r.ExitCode == 0 {
			t.Fatalf("expected forbidden shell syntax %q to fail", cmd)
		}
	}
}
