package openaitunnel

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	tunnelclient "github.com/openai/tunnel-client"

	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

type Config struct {
	TunnelID            string
	APIKey              string
	OrganizationID      string
	ControlPlaneBaseURL string
}

type execArgs struct {
	Command string `json:"command" jsonschema:"Command line to execute in /mcp space (e.g. 'ls /mcp/tools', 'grep -i flash /mcp/tools', '/mcp/tools/build --help')"`
	Stdin   string `json:"stdin,omitempty" jsonschema:"Optional standard input passed to the first command in the pipeline"`
}

// NewInMemoryMCPServer builds an MCP Go SDK server exposing the single `mcp_exec` tool
// backed directly by the gateway's VFS executor (no extra TCP port or process).
func NewInMemoryMCPServer(exec *vfs.Executor) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "mcp-gateway",
		Version: "0.1.0",
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mcp_exec",
		Description: "Execute Unix-like discovery and tool invocation commands against the virtual /mcp filesystem (ls, grep, find, cat, head, tail, /mcp/tools/<name>, wait, kill, pipes |).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args execArgs) (*mcp.CallToolResult, any, error) {
		res := exec.Exec(ctx, "openai-tunnel", args.Command, args.Stdin)
		if res.ExitCode != 0 {
			msg := res.Stderr
			if msg == "" {
				msg = "command failed"
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: msg}},
				IsError: true,
			}, nil, nil
		}

		if len(res.Content) > 0 {
			var contents []mcp.Content
			for _, blk := range res.Content {
				switch blk.Type {
				case "image":
					if decoded, err := base64.StdEncoding.DecodeString(blk.Data); err == nil {
						contents = append(contents, &mcp.ImageContent{
							Data:     decoded,
							MIMEType: blk.MimeType,
						})
					}
				default:
					contents = append(contents, &mcp.TextContent{Text: blk.Text})
				}
			}
			return &mcp.CallToolResult{Content: contents}, nil, nil
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: res.Stdout}},
		}, nil, nil
	})

	return srv
}

type Runner struct {
	client     *tunnelclient.Client
	stopServer context.CancelFunc
}

func Start(ctx context.Context, cfg Config, exec *vfs.Executor) (*Runner, error) {
	srv := NewInMemoryMCPServer(exec)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverCtx, stopServer := context.WithCancel(ctx)
	go func() {
		if err := srv.Run(serverCtx, serverTransport); err != nil && serverCtx.Err() == nil {
			log.Printf("openai-tunnel in-memory MCP server stopped: %v", err)
		}
	}()

	tc, err := tunnelclient.New(tunnelclient.Config{
		TunnelID:            cfg.TunnelID,
		APIKey:              cfg.APIKey,
		OrganizationID:      cfg.OrganizationID,
		ControlPlaneBaseURL: cfg.ControlPlaneBaseURL,
	}, clientTransport)
	if err != nil {
		stopServer()
		return nil, fmt.Errorf("init openai tunnel-client: %w", err)
	}
	if err := tc.Start(ctx); err != nil {
		stopServer()
		return nil, fmt.Errorf("start openai tunnel-client: %w", err)
	}
	return &Runner{client: tc, stopServer: stopServer}, nil
}

func (r *Runner) Stop(ctx context.Context) {
	if r == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = r.client.Stop(stopCtx)
	r.stopServer()
}
