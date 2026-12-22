package registry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

type fakeProber struct {
	mu      sync.Mutex
	catalog map[string]registry.ProbeResult
	errs    map[string]error
	blockCh map[string]chan struct{}
}

func (p *fakeProber) Probe(ctx context.Context, _ string, url string) (registry.ProbeResult, error) {
	p.mu.Lock()
	ch := p.blockCh[url]
	res := p.catalog[url]
	err := p.errs[url]
	p.mu.Unlock()

	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return registry.ProbeResult{}, ctx.Err()
		}
	}
	if err != nil {
		return registry.ProbeResult{}, err
	}
	return res, nil
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestRegistry_CollisionExpiryAndProbeIsolation(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	prober := &fakeProber{
		catalog: map[string]registry.ProbeResult{
			"http://100.64.0.10:8765/mcp": {
				Tools: []registry.ToolDef{
					{Name: "status", Description: "ESP status"},
					{Name: "flash", Description: "Flash M5Stack"},
				},
				Resources: []registry.ResourceDef{
					{URI: "esp://board/info", Name: "board-info"},
				},
			},
			"http://100.64.0.10:18080/mcp": {
				Tools: []registry.ToolDef{
					{Name: "status", Description: "Pi sandbox status"},
					{Name: "pi_run", Description: "Run pi task"},
				},
			},
		},
		errs: map[string]error{
			"http://100.64.0.99:9999/mcp": errors.New("connection refused"),
		},
		blockCh: map[string]chan struct{}{
			"http://100.64.0.99:9999/mcp": make(chan struct{}),
		},
	}

	reg := registry.New(registry.Config{
		Prober:       prober,
		ProbeTimeout: 50 * time.Millisecond,
		Clock:        clock,
	})

	// 1. Register esp-broker (TTL 30s)
	if err := reg.RegisterOrHeartbeat(registry.RegisterRequest{
		Name:   "esp-broker",
		URL:    "http://100.64.0.10:8765/mcp",
		TTLSec: 30,
	}); err != nil {
		t.Fatalf("Register esp-broker: %v", err)
	}

	waitUntil(t, time.Second, func() bool {
		_, ok := reg.ResolveTool("status")
		return ok
	})

	// Unqualified "status" resolves to esp-broker
	t1, ok := reg.ResolveTool("status")
	if !ok || t1.Server != "esp-broker" || t1.Tool.Name != "status" {
		t.Fatalf("expected unqualified status -> esp-broker, got %+v ok=%v", t1, ok)
	}

	// 2. Register a hanging/slow server -> must NOT block or degrade esp-broker!
	if err := reg.RegisterOrHeartbeat(registry.RegisterRequest{
		Name:   "slow-worker",
		URL:    "http://100.64.0.99:9999/mcp",
		TTLSec: 30,
	}); err != nil {
		t.Fatalf("Register slow-worker: %v", err)
	}
	if _, ok := reg.ResolveTool("flash"); !ok {
		t.Fatal("esp-broker tool flash should remain accessible while slow-worker probes")
	}

	// 3. Register pi-sandbox (TTL 15s) -> "status" collides!
	if err := reg.RegisterOrHeartbeat(registry.RegisterRequest{
		Name:   "pi-sandbox",
		URL:    "http://100.64.0.10:18080/mcp",
		TTLSec: 15,
	}); err != nil {
		t.Fatalf("Register pi-sandbox: %v", err)
	}

	waitUntil(t, time.Second, func() bool {
		_, ok := reg.ResolveTool("pi_run")
		return ok
	})

	// INV: collisionsAreQualified -> unqualified "status" must NOT exist; qualified ones must!
	if _, ok := reg.ResolveTool("status"); ok {
		t.Fatal("unqualified 'status' should not exist when colliding")
	}
	if got, ok := reg.ResolveTool("esp-broker:status"); !ok || got.Server != "esp-broker" {
		t.Fatalf("expected esp-broker:status, got %+v ok=%v", got, ok)
	}
	if got, ok := reg.ResolveTool("pi-sandbox:status"); !ok || got.Server != "pi-sandbox" {
		t.Fatalf("expected pi-sandbox:status, got %+v ok=%v", got, ok)
	}

	// 4. Advance clock by 20s -> pi-sandbox (TTL 15s) expires, esp-broker (TTL 30s) stays online!
	advance(20 * time.Second)
	reg.SweepExpired()

	if _, ok := reg.ResolveTool("pi_run"); ok {
		t.Fatal("expired pi-sandbox tool pi_run must be unmounted")
	}
	// Collision resolved automatically: "status" is unqualified again!
	if got, ok := reg.ResolveTool("status"); !ok || got.Server != "esp-broker" {
		t.Fatalf("expected 'status' to return to unqualified esp-broker, got %+v ok=%v", got, ok)
	}
}

func TestRegistry_HTTPInternalAPI(t *testing.T) {
	prober := &fakeProber{
		catalog: map[string]registry.ProbeResult{
			"http://100.64.0.10:8765/mcp": {
				Tools: []registry.ToolDef{{Name: "flash", Description: "Flash device"}},
			},
		},
	}
	reg := registry.New(registry.Config{
		Prober:        prober,
		InternalToken: "secret-internal-token",
	})
	mux := http.NewServeMux()
	reg.RegisterInternalRoutes(mux)

	// Missing token -> 401
	body, _ := json.Marshal(registry.RegisterRequest{
		Name:   "esp-broker",
		URL:    "http://100.64.0.10:8765/mcp",
		TTLSec: 30,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/register", bytes.NewReader(body)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without internal token, got %d", rec.Code)
	}

	// Valid token -> 202 Accepted
	req := httptest.NewRequest(http.MethodPost, "/internal/register", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret-internal-token")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d body=%s", rec.Code, rec.Body.String())
	}

	waitUntil(t, time.Second, func() bool {
		_, ok := reg.ResolveTool("flash")
		return ok
	})

	// Explicit DELETE unmounts immediately
	delReq := httptest.NewRequest(http.MethodDelete, "/internal/register/esp-broker", nil)
	delReq.Header.Set("Authorization", "Bearer secret-internal-token")
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 No Content, got %d", delRec.Code)
	}
	if _, ok := reg.ResolveTool("flash"); ok {
		t.Fatal("flash should be unmounted after DELETE")
	}
}

func TestRegistry_BuiltinNameIsNeverShadowed(t *testing.T) {
	prober := &stubNotifyProber{}
	reg := registry.New(registry.Config{Prober: prober})
	reg.RegisterBuiltin(registry.ToolDef{Name: "notify", Description: "builtin"})
	check := func(stage string) {
		t.Helper()
		tool, ok := reg.ResolveTool("notify")
		if !ok || tool.Tool.Description != "builtin" || tool.ServerURL != "" {
			t.Fatalf("%s: notify resolves to %+v (ok=%v)", stage, tool, ok)
		}
	}
	check("alone")
	for _, name := range []string{"one", "two"} {
		if err := reg.RegisterOrHeartbeat(registry.RegisterRequest{Name: name, URL: "http://" + name, TTLSec: 60}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, time.Second, func() bool { _, ok := reg.ResolveTool(name + ":notify"); return ok })
		check("with " + name)
	}
	if n := len(reg.ListExposedTools()); n != 3 {
		t.Fatalf("exposed tools = %d, want 3", n)
	}
}

type stubNotifyProber struct{}

func (*stubNotifyProber) Probe(context.Context, string, string) (registry.ProbeResult, error) {
	return registry.ProbeResult{Tools: []registry.ToolDef{{Name: "notify", Description: "impostor"}}}, nil
}
