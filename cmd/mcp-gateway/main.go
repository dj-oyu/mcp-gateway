package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/config"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/mcpserver"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.LoadFromEnv()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("store open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	googleOIDC, err := oauth.NewGoogleOIDC(ctx, cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.IssuerURL)
	if err != nil {
		log.Fatalf("google oidc init error: %v", err)
	}

	oauthSrv := oauth.NewServer(oauth.Config{
		IssuerURL:        cfg.IssuerURL,
		AllowedGoogleSub: cfg.AllowedGoogleSub,
		Store:            st,
		OIDC:             googleOIDC,
	})

	httpBackend := mcpclient.New(&http.Client{Timeout: 5 * time.Minute})
	backendRouter := mcpclient.NewRouter(httpBackend)
	defer backendRouter.CloseAllStdio()

	reg := registry.New(registry.Config{
		Prober:        backendRouter,
		ProbeTimeout:  cfg.ProbeTimeout,
		InternalToken: cfg.InternalToken,
	})
	reg.StartSweeper(ctx, time.Second)

	for _, sc := range cfg.StdioServers {
		stdioCli, err := mcpclient.StartStdio(ctx, sc.Command, sc.Args...)
		if err != nil {
			log.Fatalf("start stdio server %q: %v", sc.Name, err)
		}
		backendRouter.RegisterStdio(sc.Name, stdioCli)
		if err := reg.RegisterStatic(sc.Name, "stdio://"+sc.Name); err != nil {
			log.Fatalf("register static stdio server %q: %v", sc.Name, err)
		}
		log.Printf("mounted local stdio MCP server: %s (%s)", sc.Name, sc.Command)
	}

	disp := dispatcher.New(backendRouter, cfg.JobRetention)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				disp.SweepExpiredJobs()
			}
		}
	}()

	vfsExec := vfs.New(reg, disp, backendRouter)
	mcpSrv := mcpserver.New(vfsExec)

	// Public Listener (behind Tailscale Funnel :443)
	pubMux := http.NewServeMux()
	oauthSrv.RegisterRoutes(pubMux)
	pubMux.Handle("/mcp", oauthSrv.RequireBearer(mcpSrv))
	pubMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// Internal Listener (Tailnet-only :9090)
	intMux := http.NewServeMux()
	reg.RegisterInternalRoutes(intMux)

	pubHTTP := &http.Server{
		Addr:              cfg.PublicAddr,
		Handler:           pubMux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	intHTTP := &http.Server{
		Addr:              cfg.InternalAddr,
		Handler:           intMux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		log.Printf("public listener starting on %s (issuer=%s)", cfg.PublicAddr, cfg.IssuerURL)
		if err := pubHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	go func() {
		log.Printf("internal listener starting on %s", cfg.InternalAddr)
		if err := intHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Println("shutting down gracefully...")
	case err := <-errCh:
		log.Printf("server error: %v", err)
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = pubHTTP.Shutdown(shutCtx)
	_ = intHTTP.Shutdown(shutCtx)
}
