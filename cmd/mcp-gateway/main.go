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
	"github.com/dj-oyu/mcp-gateway/internal/kvstore"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/mcpserver"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/openaitunnel"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/store"
	"github.com/dj-oyu/mcp-gateway/internal/vfs"
	"github.com/dj-oyu/mcp-gateway/internal/webui"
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
	// Clean up any legacy/expired rows at startup, then hourly (0 writes when idle).
	if n, err := st.SweepExpired(ctx, time.Now()); err == nil && n > 0 {
		log.Printf("swept %d expired sqlite rows at startup", n)
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n, err := st.SweepExpired(ctx, time.Now()); err == nil && n > 0 {
					log.Printf("swept %d expired sqlite rows", n)
				}
			}
		}
	}()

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

	backendClient := mcpclient.New(&http.Client{Timeout: 5 * time.Minute})
	reg := registry.New(registry.Config{
		Prober:        backendClient,
		ProbeTimeout:  cfg.ProbeTimeout,
		InternalToken: cfg.InternalToken,
	})
	reg.StartSweeper(ctx, time.Second)

	disp := dispatcher.New(backendClient, cfg.JobRetention)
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

	vfsExec := vfs.New(reg, disp, backendClient)
	mcpSrv := mcpserver.New(vfsExec)

	var tunnelRunner *openaitunnel.Runner
	if cfg.OpenAITunnelID != "" {
		tunnelRunner, err = openaitunnel.Start(ctx, openaitunnel.Config{
			TunnelID:            cfg.OpenAITunnelID,
			APIKey:              cfg.OpenAITunnelAPIKey,
			OrganizationID:      cfg.OpenAITunnelOrgID,
			ControlPlaneBaseURL: cfg.OpenAITunnelBaseURL,
		}, vfsExec)
		if err != nil {
			log.Fatalf("openai tunnel start error: %v", err)
		}
		log.Printf("embedded OpenAI Secure MCP Tunnel started (tunnel_id=%s)", cfg.OpenAITunnelID)
	}

	// Public Listener (behind Tailscale Funnel :443)
	pubMux := http.NewServeMux()
	uiSrv := webui.NewServer(webui.Config{
		IssuerURL:        cfg.IssuerURL,
		AllowedGoogleSub: cfg.AllowedGoogleSub,
		InternalToken:    cfg.InternalToken,
		Store:            st,
		OIDC:             googleOIDC,
		Registry:         reg,
		Dispatcher:       disp,
	})
	oauthSrv.SetUICallback(uiSrv.HandleCallback)
	oauthSrv.RegisterRoutes(pubMux)
	uiSrv.RegisterRoutes(pubMux)
	pubMux.Handle("/mcp", oauthSrv.RequireBearer(mcpSrv))
	pubMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// Internal Listener (Tailnet-only :9090)
	intMux := http.NewServeMux()
	reg.RegisterInternalRoutes(intMux)
	kvHandler := kvstore.NewHandler(kvstore.Config{
		Store:         st,
		InternalToken: cfg.InternalToken,
	})
	kvHandler.RegisterInternalRoutes(intMux)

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
	tunnelRunner.Stop(shutCtx)
	_ = pubHTTP.Shutdown(shutCtx)
	_ = intHTTP.Shutdown(shutCtx)
}
