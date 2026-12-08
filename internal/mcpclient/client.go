package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type ToolCallResult struct {
	Text    string
	Content []ContentBlock
	IsError bool
}

type Client struct {
	httpClient *http.Client
	nextID     atomic.Int64
}

func New(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{httpClient: httpClient}
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (c *Client) Probe(ctx context.Context, _ string, serverURL string) (registry.ProbeResult, error) {
	sessionID, err := c.initialize(ctx, serverURL)
	if err != nil {
		return registry.ProbeResult{}, fmt.Errorf("initialize: %w", err)
	}

	var toolsResp struct {
		Tools []registry.ToolDef `json:"tools"`
	}
	if err := c.call(ctx, serverURL, sessionID, "tools/list", map[string]any{}, &toolsResp); err != nil {
		return registry.ProbeResult{}, fmt.Errorf("tools/list: %w", err)
	}

	var resResp struct {
		Resources []registry.ResourceDef `json:"resources"`
	}
	// resources/list is optional for backends that only serve tools
	_ = c.call(ctx, serverURL, sessionID, "resources/list", map[string]any{}, &resResp)

	return registry.ProbeResult{
		Tools:     toolsResp.Tools,
		Resources: resResp.Resources,
	}, nil
}

func (c *Client) CallTool(ctx context.Context, serverURL, toolName string, args map[string]any) (ToolCallResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	sessionID, err := c.initialize(ctx, serverURL)
	if err != nil {
		return ToolCallResult{}, fmt.Errorf("initialize: %w", err)
	}

	var resp struct {
		Content []ContentBlock `json:"content"`
		IsError bool           `json:"isError"`
	}
	err = c.call(ctx, serverURL, sessionID, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, &resp)
	if err != nil {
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

func (c *Client) ReadResource(ctx context.Context, serverURL, uri string) (string, error) {
	sessionID, err := c.initialize(ctx, serverURL)
	if err != nil {
		return "", fmt.Errorf("initialize: %w", err)
	}

	var resp struct {
		Contents []struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"contents"`
	}
	err = c.call(ctx, serverURL, sessionID, "resources/read", map[string]any{"uri": uri}, &resp)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, item := range resp.Contents {
		parts = append(parts, item.Text)
	}
	return strings.Join(parts, "\n"), nil
}

func (c *Client) initialize(ctx context.Context, serverURL string) (string, error) {
	id := c.nextID.Add(1)
	reqBody := rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  "initialize",
		Params: map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "mcp-gateway", "version": "0.1.0"},
		},
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if tok := registry.BackendAuthTokenFromContext(ctx); tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer func() { _ = httpResp.Body.Close() }()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return "", fmt.Errorf("http %d: %s", httpResp.StatusCode, strings.TrimSpace(string(body)))
	}
	if _, err := decodeRPCResponse(httpResp, id); err != nil {
		return "", err
	}
	sessionID := httpResp.Header.Get("Mcp-Session-Id")

	// Best-effort notifications/initialized
	notifRaw, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized"})
	if notifReq, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, bytes.NewReader(notifRaw)); err == nil {
		notifReq.Header.Set("Content-Type", "application/json")
		if tok := registry.BackendAuthTokenFromContext(ctx); tok != "" {
			notifReq.Header.Set("Authorization", "Bearer "+tok)
		}
		if sessionID != "" {
			notifReq.Header.Set("Mcp-Session-Id", sessionID)
		}
		if r, err := c.httpClient.Do(notifReq); err == nil {
			_ = r.Body.Close()
		}
	}
	return sessionID, nil
}

func (c *Client) call(ctx context.Context, serverURL, sessionID, method string, params any, out any) error {
	id := c.nextID.Add(1)
	raw, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if tok := registry.BackendAuthTokenFromContext(ctx); tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	if sessionID != "" {
		httpReq.Header.Set("Mcp-Session-Id", sessionID)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = httpResp.Body.Close() }()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return fmt.Errorf("http %d: %s", httpResp.StatusCode, strings.TrimSpace(string(body)))
	}
	rpcResp, err := decodeRPCResponse(httpResp, id)
	if err != nil {
		return err
	}
	if out != nil && len(rpcResp.Result) > 0 {
		if err := json.Unmarshal(rpcResp.Result, out); err != nil {
			return fmt.Errorf("decode result: %w", err)
		}
	}
	return nil
}

func decodeRPCResponse(resp *http.Response, expectedID int64) (rpcResponse, error) {
	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "text/event-stream") {
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			var r rpcResponse
			if err := json.Unmarshal([]byte(payload), &r); err != nil {
				continue
			}
			if r.ID != nil && *r.ID == expectedID {
				if r.Error != nil {
					return r, fmt.Errorf("rpc error %d: %s", r.Error.Code, r.Error.Message)
				}
				return r, nil
			}
		}
		if err := scanner.Err(); err != nil {
			return rpcResponse{}, err
		}
		return rpcResponse{}, errors.New("sse stream ended without matching rpc response")
	}

	var r rpcResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return rpcResponse{}, fmt.Errorf("decode json-rpc: %w", err)
	}
	if r.ID == nil || *r.ID != expectedID {
		return rpcResponse{}, fmt.Errorf("json-rpc id mismatch: expected %d", expectedID)
	}
	if r.Error != nil {
		return r, fmt.Errorf("rpc error %d: %s", r.Error.Code, r.Error.Message)
	}
	return r, nil
}
