package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ntfyTopicRe = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)
var internalURLRe = regexp.MustCompile(`^https?://(\[[0-9a-fA-F:]+\]|[A-Za-z0-9.-]+)(:[0-9]{1,5})?$`)
var talkURLRe = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)

type Config struct {
	PublicAddr         string
	InternalAddr       string
	IssuerURL          string
	DBPath             string
	GoogleClientID     string
	GoogleClientSecret string
	AllowedGoogleSub   string
	InternalToken      string
	InternalURL        string // how other machines reach InternalAddr
	SetupDir           string
	TalkURL            string // mcp-talk, only used for links
	ProbeTimeout        time.Duration
	JobRetention        time.Duration
	OpenAITunnelID      string
	OpenAITunnelAPIKey  string
	OpenAITunnelOrgID   string
	OpenAITunnelBaseURL string
	AttentionHistory    time.Duration
	AttentionPushAfter  time.Duration
	AttentionStale      time.Duration
	NtfyURL             string
	NtfyTopicUrgent     string
	NtfyTopicNormal     string
	NtfyToken           string
}

func LoadFromEnv() (Config, error) {
	cfg := Config{
		PublicAddr:         envOrDefault("GW_PUBLIC_ADDR", "127.0.0.1:8080"),
		InternalAddr:       envOrDefault("GW_INTERNAL_ADDR", "127.0.0.1:9090"),
		IssuerURL:          strings.TrimRight(os.Getenv("GW_ISSUER_URL"), "/"),
		DBPath:             envOrDefault("GW_DB_PATH", "./data/gateway.db"),
		GoogleClientID:     os.Getenv("GW_GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GW_GOOGLE_CLIENT_SECRET"),
		AllowedGoogleSub:   os.Getenv("GW_ALLOWED_GOOGLE_SUB"),
		InternalToken:      os.Getenv("GW_INTERNAL_TOKEN"),
		SetupDir:           envOrDefault("GW_SETUP_DIR", "/usr/local/share/mcp-gateway/setup"),
		ProbeTimeout:        time.Duration(envIntOrDefault("GW_PROBE_TIMEOUT_SEC", 5)) * time.Second,
		JobRetention:        time.Duration(envIntOrDefault("GW_JOB_RETENTION_SEC", 3600)) * time.Second,
		OpenAITunnelID:      strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_ID")),
		OpenAITunnelAPIKey:  strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_API_KEY")),
		OpenAITunnelOrgID:   strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_ORG_ID")),
		OpenAITunnelBaseURL: strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_BASE_URL")),
		AttentionHistory:    time.Duration(envIntOrDefault("GW_ATTENTION_RETENTION_DAYS", 90)) * 24 * time.Hour,
		AttentionPushAfter:  time.Duration(envIntOrDefault("GW_ATTENTION_PUSH_AFTER_SEC", 60)) * time.Second,
		AttentionStale:      time.Duration(envIntOrDefault("GW_ATTENTION_STALE_SEC", 7200)) * time.Second,
		NtfyURL:             strings.TrimRight(envOrDefault("GW_NTFY_URL", "https://ntfy.sh"), "/"),
		NtfyTopicUrgent:     strings.TrimSpace(os.Getenv("GW_NTFY_TOPIC_URGENT")),
		NtfyTopicNormal:     strings.TrimSpace(os.Getenv("GW_NTFY_TOPIC_NORMAL")),
		NtfyToken:           strings.TrimSpace(os.Getenv("GW_NTFY_TOKEN")),
	}

	var missing []string
	if cfg.IssuerURL == "" {
		missing = append(missing, "GW_ISSUER_URL")
	}
	if cfg.GoogleClientID == "" {
		missing = append(missing, "GW_GOOGLE_CLIENT_ID")
	}
	if cfg.GoogleClientSecret == "" {
		missing = append(missing, "GW_GOOGLE_CLIENT_SECRET")
	}
	if cfg.AllowedGoogleSub == "" {
		missing = append(missing, "GW_ALLOWED_GOOGLE_SUB")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	if (cfg.OpenAITunnelID != "") != (cfg.OpenAITunnelAPIKey != "") {
		return Config{}, fmt.Errorf("GW_OPENAI_TUNNEL_ID and GW_OPENAI_TUNNEL_API_KEY must either both be set or both be omitted")
	}
	if err := cfg.validateNtfy(); err != nil {
		return Config{}, err
	}
	var err error
	if cfg.InternalURL, err = internalURL(os.Getenv("GW_INTERNAL_URL"), cfg.InternalAddr); err != nil {
		return Config{}, err
	}
	cfg.TalkURL = strings.TrimRight(strings.TrimSpace(os.Getenv("GW_TALK_URL")), "/")
	if cfg.TalkURL != "" && !talkURLRe.MatchString(cfg.TalkURL) {
		return Config{}, fmt.Errorf("GW_TALK_URL must look like https://gateway.example.ts.net:8444")
	}
	return cfg, nil
}

// internalURL is the given address, or the one that follows from the listener. It is empty when the
// listener has no address that means anything on another machine. The value ends up in scripts.
func internalURL(given, addr string) (string, error) {
	given = strings.TrimRight(strings.TrimSpace(given), "/")
	if given == "" {
		host, _, err := net.SplitHostPort(addr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
			return "", nil
		}
		return "http://" + addr, nil
	}
	if !internalURLRe.MatchString(given) {
		return "", fmt.Errorf("GW_INTERNAL_URL must look like http://100.64.0.1:9780")
	}
	return given, nil
}

// validateNtfy never repeats a topic in its errors: topics are secrets.
func (cfg Config) validateNtfy() error {
	if cfg.NtfyTopicUrgent == "" && cfg.NtfyTopicNormal == "" {
		return nil // delivery is off
	}
	if cfg.NtfyTopicUrgent == "" || cfg.NtfyTopicNormal == "" {
		return fmt.Errorf("GW_NTFY_TOPIC_URGENT and GW_NTFY_TOPIC_NORMAL must either both be set or both be omitted")
	}
	if !ntfyTopicRe.MatchString(cfg.NtfyTopicUrgent) || !ntfyTopicRe.MatchString(cfg.NtfyTopicNormal) {
		return fmt.Errorf("GW_NTFY_TOPIC_URGENT and GW_NTFY_TOPIC_NORMAL may only use letters, digits, - and _ (64 at most)")
	}
	if u, err := url.Parse(cfg.NtfyURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" {
		return fmt.Errorf("GW_NTFY_URL must be a server root such as https://ntfy.sh")
	}
	return nil
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envIntOrDefault(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}
