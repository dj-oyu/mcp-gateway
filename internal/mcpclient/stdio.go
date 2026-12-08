package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

// StdioClient communicates with a local stdio MCP server (e.g. esp32s3-hw-mcp)
// and demultiplexes concurrent JSON-RPC requests using monotonic internal IDs.
type StdioClient struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[int64]chan rpcResponse
	nextID    atomic.Int64

	initOnce sync.Once
	initErr  error

	closedCh chan struct{}
	closeErr error
}

// StartStdio launches a local stdio MCP server subprocess.
func StartStdio(ctx context.Context, command string, args ...string) (*StdioClient, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start stdio server %q: %w", command, err)
	}
	c := newStdioClient(stdin, stdout, cmd)
	return c, nil
}

// NewStdioFromPipes constructs a StdioClient over arbitrary io pipes (useful for tests).
func NewStdioFromPipes(stdin io.WriteCloser, stdout io.Reader) *StdioClient {
	return newStdioClient(stdin, stdout, nil)
}

func newStdioClient(stdin io.WriteCloser, stdout io.Reader, cmd *exec.Cmd) *StdioClient {
	c := &StdioClient{
		cmd:      cmd,
		stdin:    stdin,
		pending:  make(map[int64]chan rpcResponse),
		closedCh: make(chan struct{}),
	}
	go c.readLoop(stdout)
	return c
}

func (c *StdioClient) readLoop(stdout io.Reader) {
	defer func() {
		close(c.closedCh)
		c.pendingMu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if resp.ID == nil {
			continue
		}
		c.pendingMu.Lock()
		ch, ok := c.pending[*resp.ID]
		if ok {
			delete(c.pending, *resp.ID)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- resp
		}
	}
	if err := scanner.Err(); err != nil {
		c.closeErr = err
	}
}

func (c *StdioClient) IsAlive() bool {
	select {
	case <-c.closedCh:
		return false
	default:
		return true
	}
}

func (c *StdioClient) Close() error {
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
	return nil
}

func (c *StdioClient) ensureInitialized(ctx context.Context) error {
	c.initOnce.Do(func() {
		c.initErr = c.call(ctx, "initialize", map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "mcp-gateway", "version": "0.1.0"},
		}, nil)
		if c.initErr == nil {
			_ = c.notify("notifications/initialized")
		}
	})
	return c.initErr
}

func (c *StdioClient) notify(method string) error {
	raw, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method})
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(append(raw, '\n'))
	return err
}

func (c *StdioClient) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	respCh := make(chan rpcResponse, 1)

	c.pendingMu.Lock()
	select {
	case <-c.closedCh:
		c.pendingMu.Unlock()
		return errors.New("stdio server closed")
	default:
		c.pending[id] = respCh
	}
	c.pendingMu.Unlock()

	cleanup := func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}

	raw, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		cleanup()
		return err
	}

	c.writeMu.Lock()
	_, writeErr := c.stdin.Write(append(raw, '\n'))
	c.writeMu.Unlock()
	if writeErr != nil {
		cleanup()
		return writeErr
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			return errors.New("stdio server closed while awaiting response")
		}
		if resp.Error != nil {
			return fmt.Errorf("rpc error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode result: %w", err)
			}
		}
		return nil
	case <-ctx.Done():
		cleanup()
		return ctx.Err()
	}
}

func (c *StdioClient) Probe(ctx context.Context) (registry.ProbeResult, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return registry.ProbeResult{}, fmt.Errorf("initialize: %w", err)
	}
	var toolsResp struct {
		Tools []registry.ToolDef `json:"tools"`
	}
	if err := c.call(ctx, "tools/list", map[string]any{}, &toolsResp); err != nil {
		return registry.ProbeResult{}, fmt.Errorf("tools/list: %w", err)
	}
	var resResp struct {
		Resources []registry.ResourceDef `json:"resources"`
	}
	_ = c.call(ctx, "resources/list", map[string]any{}, &resResp)

	return registry.ProbeResult{
		Tools:     toolsResp.Tools,
		Resources: resResp.Resources,
	}, nil
}

func (c *StdioClient) CallTool(ctx context.Context, toolName string, args map[string]any) (ToolCallResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	if err := c.ensureInitialized(ctx); err != nil {
		return ToolCallResult{}, fmt.Errorf("initialize: %w", err)
	}
	var resp struct {
		Content []ContentBlock `json:"content"`
		IsError bool           `json:"isError"`
	}
	if err := c.call(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, &resp); err != nil {
		return ToolCallResult{}, err
	}
	var parts []string
	for _, item := range resp.Content {
		if item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	return ToolCallResult{
		Text:    strings.Join(parts, "\n"),
		Content: resp.Content,
		IsError: resp.IsError,
	}, nil
}

func (c *StdioClient) ReadResource(ctx context.Context, uri string) (string, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return "", fmt.Errorf("initialize: %w", err)
	}
	var resp struct {
		Contents []struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"contents"`
	}
	if err := c.call(ctx, "resources/read", map[string]any{"uri": uri}, &resp); err != nil {
		return "", err
	}
	var parts []string
	for _, item := range resp.Contents {
		parts = append(parts, item.Text)
	}
	return strings.Join(parts, "\n"), nil
}
