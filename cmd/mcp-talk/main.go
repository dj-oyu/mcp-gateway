// mcp-talk shows conversations of AI apps to their one user on another device of the Tailnet.
//
//	mcp-talk              serve
//	mcp-talk enroll       make a one-time code for the first passkey
//	mcp-talk revoke-all   end every passkey and session
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/talk"
)

func env(key, otherwise string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return otherwise
}

// The browser side trusts headers that only `tailscale serve` may set, so nobody else may reach it.
// The machine side carries keys without TLS, so it must not be on the LAN.
func checkAddresses(web, nodes string) error {
	w, err := netip.ParseAddrPort(web)
	if err != nil || !w.Addr().IsLoopback() {
		return fmt.Errorf("TALK_ADDR must be a loopback address, got %q", web)
	}
	n, err := netip.ParseAddrPort(nodes)
	if err != nil || !(n.Addr().IsLoopback() || netip.MustParsePrefix("100.64.0.0/10").Contains(n.Addr())) {
		return fmt.Errorf("TALK_NODE_ADDR must be the Tailscale address of this host, got %q", nodes)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("mcp-talk: %v", err)
	}
}

func run(args []string) error {
	web, nodes := env("TALK_ADDR", "127.0.0.1:8790"), os.Getenv("TALK_NODE_ADDR")
	origin := os.Getenv("TALK_ORIGIN")
	s, err := talk.New(talk.Config{
		Origin:  origin,
		User:    os.Getenv("TALK_USER"),
		NodeURL: env("TALK_NODE_URL", "http://"+nodes),
		DB:      env("TALK_DB", "/var/lib/mcp-talk/talk.db"),
		Setup:   env("TALK_SETUP_DIR", "/usr/local/share/mcp-gateway/setup"),
	})
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "enroll":
		code, ends, err := s.ConsoleCode()
		if err != nil {
			return err
		}
		fmt.Printf("%s を開き、「この端末を登録する」に次のコードを入れてください（%s まで、1 回限り）\n\n    %s\n\n",
			origin, ends.Local().Format("15:04"), code)
		return nil
	case len(args) == 1 && args[0] == "revoke-all":
		if err := s.RevokeAll(); err != nil {
			return err
		}
		fmt.Println("すべてのパスキーとログインを無効にしました。登録し直すには: mcp-talk enroll")
		return nil
	default:
		return errors.New("usage: mcp-talk [enroll | revoke-all]")
	}

	if err := checkAddresses(web, nodes); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := func(addr string, h http.Handler) *http.Server {
		return &http.Server{
			Addr: addr, Handler: h,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       time.Minute,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    16 << 10,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}
	}
	log.Printf("mcp-talk: browsers on %s (%s), machines on %s", web, origin, nodes)
	return talk.Serve(ctx, server(web, s.Handler()), server(nodes, s.NodeHandler()))
}
