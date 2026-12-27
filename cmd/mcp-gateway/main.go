package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/config"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/kvstore"
	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/mcpserver"
	"github.com/dj-oyu/mcp-gateway/internal/oauth"
	"github.com/dj-oyu/mcp-gateway/internal/openaitunnel"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
	"github.com/dj-oyu/mcp-gateway/internal/setup"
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
	sweep := func() {
		now := time.Now()
		if n, err := st.SweepExpired(ctx, now); err != nil {
			log.Printf("sweep error: %v", err)
		} else if n > 0 {
			log.Printf("swept %d expired sqlite rows", n)
		}
		if n, err := st.SweepAttention(ctx, now, store.AttentionRetention{
			DoneExpiry: attention.DoneExpiry,
			History:    cfg.AttentionHistory,
		}); err != nil {
			log.Printf("attention sweep error: %v", err)
		} else if n > 0 {
			log.Printf("swept %d attention rows", n)
		}
		if n, err := st.SweepMailbox(ctx, now, cfg.MailboxRetention); err != nil {
			log.Printf("mailbox sweep error: %v", err)
		} else if n > 0 {
			log.Printf("swept %d mailbox rows", n)
		}
	}
	sweep()
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sweep()
			}
		}
	}()

	googleOIDC, err := oauth.NewGoogleOIDC(ctx, cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.IssuerURL)
	if err != nil {
		log.Fatalf("google oidc init error: %v", err)
	}

	peers, err := mailbox.LoadPeers(cfg.MailboxPeersFile, cfg.MailboxPeers, os.Getenv)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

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

	attn := attention.New(attention.Config{
		Store:         st,
		InternalToken: cfg.InternalToken,
		StaleAfter:    cfg.AttentionStale,
	})

	box := mailbox.New(mailbox.Config{
		Store:      st,
		Peers:      peers,
		ClientName: cfg.MailboxClient,
		TTL:        cfg.MailboxTTL,
		Limits: store.MailboxLimits{
			Lease:           cfg.MailboxLease,
			MaxReturns:      mailbox.MaxReturns,
			PerConversation: cfg.MailboxPerConversation,
			PerHour:         cfg.MailboxPerHour,
			PerDay:          cfg.MailboxPerDay,
			OpenPerPair:     cfg.MailboxOpenRequests,
		},
	})
	if err := box.LoadStarts(ctx); err != nil {
		log.Fatalf("mailbox: read start URLs: %v", err)
	}
	go box.Run(ctx)
	if cfg.MailboxPeersFile != "" {
		go box.WatchPeers(ctx, cfg.MailboxPeersFile, os.Getenv)
	}
	woken := make(chan struct{})
	go func() {
		defer close(woken)
		box.RunWaker(ctx)
	}()
	// Runs before the store closes, so the last outcome is saved.
	defer func() {
		stop()
		<-woken
	}()

	oauthSrv := oauth.NewServer(oauth.Config{
		MailboxAgents: func() []oauth.MailboxAgent {
			var out []oauth.MailboxAgent
			for _, p := range box.Peers() {
				out = append(out, oauth.MailboxAgent{Name: p.Name, Title: p.Title})
			}
			return out
		},
		NewMailboxAgent: &oauth.NewMailboxAgent{Suggest: box.SuggestAgent, Add: func(ctx context.Context, name, title string) (string, error) {
			err := box.AddAgent(ctx, name, title)
			if why := mailbox.StartError(""); errors.As(err, &why) {
				return why.Error(), nil
			}
			return "", err
		}},
		IssuerURL:        cfg.IssuerURL,
		AllowedGoogleSub: cfg.AllowedGoogleSub,
		Store:            st,
		OIDC:             googleOIDC,
	})

	setupSvc := setup.New(setup.Config{GatewayURL: cfg.InternalURL, InternalToken: cfg.InternalToken, Dir: cfg.SetupDir})

	vfsExec := vfs.New(reg, disp, backendClient)
	vfsExec.MountAttention(attn)
	vfsExec.MountMailbox(box)
	mcpSrv := mcpserver.New(vfsExec, box)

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

	if cfg.NtfyTopicUrgent != "" {
		deliverer := attention.NewDeliverer(attention.NtfyConfig{
			Store:       st,
			URL:         cfg.NtfyURL,
			UrgentTopic: cfg.NtfyTopicUrgent,
			NormalTopic: cfg.NtfyTopicNormal,
			Token:       cfg.NtfyToken,
			IssuerURL:   cfg.IssuerURL,
			PushAfter:   cfg.AttentionPushAfter,
		})
		delivered := make(chan struct{})
		go func() {
			defer close(delivered)
			deliverer.Run(ctx)
		}()
		// Runs before the store closes, so the last outcome is saved.
		defer func() {
			stop()
			<-delivered
		}()
		log.Printf("ntfy delivery started (server=%s)", cfg.NtfyURL)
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
		Attention:        attn,
		Mailbox:          box,
		Setup:            setupSvc,
		AttentionStale:   cfg.AttentionStale,
		TalkURL:          cfg.TalkURL,
		PhoneEnabled:     cfg.NtfyTopicUrgent != "",
	})
	oauthSrv.SetUICallback(uiSrv.HandleCallback)
	oauthSrv.RegisterRoutes(pubMux)
	uiSrv.RegisterRoutes(pubMux)
	pubMux.Handle("/mcp", oauthSrv.RequireBearer(attention.IdentifyAgent(oauth.ClientIDFromContext, mcpSrv)))
	// Outside agents get in with a key or an OAuth token that opens nothing else.
	pubMux.Handle("/agents/mcp", mcpserver.NewAgentServer(box, cfg.IssuerURL))
	attn.RegisterPublicRoutes(pubMux)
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
	attn.RegisterInternalRoutes(intMux)
	setupSvc.RegisterInternalRoutes(intMux)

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
