// Package setup hands out what a new PC or board needs to report to this gateway: an install
// script, the node agent, and (for a one-time code) the shared token. See docs/spec/06-attention.md §5.5.
package setup

import (
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	codeLife = 30 * time.Minute
	maxCodes = 20
)

// files are all that is served from Config.Dir. deploy/setup/build.ps1 makes them.
var files = []string{
	"mcp-node-agent-linux-x86_64",
	"mcp-node-agent-linux-aarch64",
	"mcp-node-agent-windows-x86_64.exe",
	"Run-NodeAgentService.ps1",
}

//go:embed install.sh
var installSh string

//go:embed install.ps1
var installPs1 string

var (
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

	ErrName = errors.New("名前は小文字の英数字と - _ で、32 文字までです")
)

type Config struct {
	GatewayURL    string // how other machines reach the internal listener
	InternalToken string
	Dir           string
	Clock         func() time.Time
}

type Service struct {
	cfg Config

	mu    sync.Mutex
	codes map[[32]byte]time.Time // hash -> end of life; RAM only
}

func New(cfg Config) *Service {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &Service{cfg: cfg, codes: map[[32]byte]time.Time{}}
}

// Problem says why nothing can be installed from here, or "".
func (s *Service) Problem() string {
	if s.cfg.InternalToken == "" {
		return "gateway に GW_INTERNAL_TOKEN が設定されていません"
	}
	if s.cfg.GatewayURL == "" {
		return "gateway に GW_INTERNAL_URL（ほかの機器から見た内部用 URL）を設定してください"
	}
	for _, n := range files {
		if _, err := os.Stat(filepath.Join(s.cfg.Dir, n)); err != nil {
			return "配布ファイル " + n + " がありません。deploy/setup/build.ps1 で作り、gateway に配備してください"
		}
	}
	return ""
}

// NewCode returns a code that can be exchanged for the internal token once.
func (s *Service) NewCode() (string, time.Time) {
	code, now := rand.Text(), s.cfg.Clock() // 130 random bits
	until := now.Add(codeLife)
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest [32]byte
	for h, t := range s.codes {
		if !now.Before(t) {
			delete(s.codes, h)
		} else if old, ok := s.codes[oldest]; !ok || t.Before(old) {
			oldest = h
		}
	}
	if len(s.codes) >= maxCodes {
		delete(s.codes, oldest)
	}
	s.codes[sha256.Sum256([]byte(code))] = until
	return code, until
}

func (s *Service) redeem(code string) bool {
	h := sha256.Sum256([]byte(code))
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.codes[h]
	delete(s.codes, h)
	return ok && s.cfg.Clock().Before(until)
}

func (s *Service) script(system, code, name string) string {
	raw := strings.ReplaceAll(installSh, "\r", "")
	if system == "windows" {
		raw = installPs1
	}
	return strings.NewReplacer("@GATEWAY@", s.cfg.GatewayURL, "@CODE@", code, "@NAME@", name).Replace(raw)
}

// Script returns the installer for "linux" or "windows" with the code filled in, and its file name.
// An empty name leaves the choice to the machine (its host name).
func (s *Service) Script(system, code, name string) ([]byte, string, error) {
	if name != "" && !nameRe.MatchString(name) {
		return nil, "", ErrName
	}
	switch system {
	case "linux":
		return []byte(s.script(system, code, name)), "install-mcp-node-agent.sh", nil
	case "windows":
		// Windows PowerShell 5.1 reads a file without the mark in the local code page.
		return []byte("\ufeff" + s.script(system, code, name)), "install-mcp-node-agent.ps1", nil
	}
	return nil, "", fmt.Errorf("unknown system %q", system)
}

// Command is the same as Script for machines without a browser: one line to paste.
func (s *Service) Command(system, code, name string) string {
	if system == "windows" {
		line := fmt.Sprintf("& ([scriptblock]::Create((irm %s/setup/install.ps1))) -Code %s", s.cfg.GatewayURL, code)
		if name != "" {
			line += " -Name " + name
		}
		return line
	}
	return strings.TrimSpace(fmt.Sprintf("curl -fsSL %s/setup/install.sh | sh -s -- %s %s", s.cfg.GatewayURL, code, name))
}

// RegisterInternalRoutes serves the Tailnet only. Scripts and programs hold no secret.
func (s *Service) RegisterInternalRoutes(mux *http.ServeMux) {
	text := func(system string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, s.script(system, "", ""))
		}
	}
	mux.HandleFunc("GET /setup/install.sh", text("linux"))
	mux.HandleFunc("GET /setup/install.ps1", text("windows"))
	mux.HandleFunc("GET /setup/files/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !slices.Contains(files, name) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, filepath.Join(s.cfg.Dir, name))
	})
	mux.HandleFunc("POST /setup/redeem", func(w http.ResponseWriter, r *http.Request) {
		code, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
		if err != nil || s.cfg.InternalToken == "" || !s.redeem(strings.TrimSpace(string(code))) {
			http.Error(w, "the code is wrong, used or too old", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, s.cfg.InternalToken+"\n")
	})
}
