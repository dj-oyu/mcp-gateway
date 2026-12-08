package mcpclient

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

// Router dispatches MCP operations to either HTTP Streamable backends (http:// / https://)
// or local stdio MCP backends (stdio://<name>).
type Router struct {
	http  *Client
	mu    sync.RWMutex
	stdio map[string]*StdioClient
}

func NewRouter(httpClient *Client) *Router {
	return &Router{
		http:  httpClient,
		stdio: make(map[string]*StdioClient),
	}
}

func (r *Router) RegisterStdio(name string, client *StdioClient) {
	r.mu.Lock()
	r.stdio[name] = client
	r.mu.Unlock()
}

func (r *Router) CloseAllStdio() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, c := range r.stdio {
		_ = c.Close()
		delete(r.stdio, name)
	}
}

func (r *Router) lookupStdio(serverURL string) (*StdioClient, bool) {
	if !strings.HasPrefix(serverURL, "stdio://") {
		return nil, false
	}
	name := strings.TrimPrefix(serverURL, "stdio://")
	r.mu.RLock()
	c, ok := r.stdio[name]
	r.mu.RUnlock()
	return c, ok
}

func (r *Router) Probe(ctx context.Context, serverName, serverURL string) (registry.ProbeResult, error) {
	if strings.HasPrefix(serverURL, "stdio://") {
		c, ok := r.lookupStdio(serverURL)
		if !ok {
			return registry.ProbeResult{}, fmt.Errorf("stdio backend not found: %s", serverURL)
		}
		return c.Probe(ctx)
	}
	return r.http.Probe(ctx, serverName, serverURL)
}

func (r *Router) CallTool(ctx context.Context, serverURL, toolName string, args map[string]any) (ToolCallResult, error) {
	if strings.HasPrefix(serverURL, "stdio://") {
		c, ok := r.lookupStdio(serverURL)
		if !ok {
			return ToolCallResult{}, fmt.Errorf("stdio backend not found: %s", serverURL)
		}
		return c.CallTool(ctx, toolName, args)
	}
	return r.http.CallTool(ctx, serverURL, toolName, args)
}

func (r *Router) ReadResource(ctx context.Context, serverURL, uri string) (string, error) {
	if strings.HasPrefix(serverURL, "stdio://") {
		c, ok := r.lookupStdio(serverURL)
		if !ok {
			return "", fmt.Errorf("stdio backend not found: %s", serverURL)
		}
		return c.ReadResource(ctx, uri)
	}
	return r.http.ReadResource(ctx, serverURL, uri)
}
