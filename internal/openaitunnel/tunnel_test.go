package openaitunnel_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/openaitunnel"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

type stubProber struct{}

func (stubProber) Probe(_ context.Context, _, _ string) (registry.ProbeResult, error) {
	return registry.ProbeResult{
		Tools: []registry.ToolDef{
			{Name: "capture", Description: "Capture M5Stack screen"},
		},
	}, nil
}

type stubCaller struct{}

func (stubCaller) CallTool(_ context.Context, _, _ string, _ map[string]any) (mcpclient.ToolCallResult, error) {
	return mcpclient.ToolCallResult{
		Text: "captured",
		Content: []mcpclient.ContentBlock{
			{Type: "text", Text: "captured"},
			{Type: "image", Data: "iVBORw0KGgo=", MimeType: "image/png"},
		},
	}, nil
}

func TestInMemoryMCPServer_ExposesMCPExecAndPreservesImages(t *testing.T) {
	reg := registry.New(registry.Config{Prober: stubProber{}})
	_ = reg.RegisterOrHeartbeat(registry.RegisterRequest{Name: "esp-broker", URL: "http://127.0.0.1:9800/mcp/esp-broker", TTLSec: 60})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.ResolveTool("capture"); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	disp := dispatcher.New(stubCaller{}, time.Hour)
	exec := vfs.New(reg, disp, nil)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	exec.MountAttention(attention.New(attention.Config{Store: st}))

	srv := openaitunnel.NewInMemoryMCPServer(exec)
	srvT, cliT := mcp.NewInMemoryTransports()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, srvT) }()

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := cli.Connect(ctx, cliT, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	toolsRes, err := sess.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || len(toolsRes.Tools) != 1 || toolsRes.Tools[0].Name != "mcp_exec" {
		t.Fatalf("expected single tool mcp_exec, got %+v err=%v", toolsRes, err)
	}

	if toolsRes.Tools[0].Description != vfs.ToolDescription || sess.InitializeResult().Instructions != vfs.Instructions {
		t.Fatal("both entrances must describe the gateway the same way")
	}
	note, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_exec",
		Arguments: map[string]any{"command": "/mcp/tools/notify --source s --kind blocked --text x"},
	})
	if err != nil || note.IsError {
		t.Fatalf("notify: %+v err=%v", note, err)
	}
	if open, _ := st.ListOpenAttentionItems(ctx); len(open) != 1 || open[0].Event.Principal != "tunnel" {
		t.Fatalf("open = %+v", open)
	}

	// 1. VFS discovery via ls /mcp/tools
	lsRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_exec",
		Arguments: map[string]any{"command": "ls /mcp/tools"},
	})
	if err != nil || lsRes.IsError {
		t.Fatalf("ls /mcp/tools failed: res=%+v err=%v", lsRes, err)
	}
	tc, ok := lsRes.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, "capture") {
		t.Fatalf("expected capture in ls output, got %+v", lsRes.Content)
	}

	// 2. Multimodal image pass-through via /mcp/tools/capture
	capRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mcp_exec",
		Arguments: map[string]any{"command": "/mcp/tools/capture"},
	})
	if err != nil || capRes.IsError || len(capRes.Content) != 2 {
		t.Fatalf("capture failed: res=%+v err=%v", capRes, err)
	}
	if img, ok := capRes.Content[1].(*mcp.ImageContent); !ok || img.MIMEType != "image/png" {
		t.Fatalf("expected image/png ImageContent, got %#v", capRes.Content[1])
	}
}
