package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	PublicAddr         string
	InternalAddr       string
	IssuerURL          string
	DBPath             string
	GoogleClientID     string
	GoogleClientSecret string
	AllowedGoogleSub   string
	InternalToken      string
	ProbeTimeout        time.Duration
	JobRetention        time.Duration
	OpenAITunnelID      string
	OpenAITunnelAPIKey  string
	OpenAITunnelOrgID   string
	OpenAITunnelBaseURL string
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
		ProbeTimeout:        time.Duration(envIntOrDefault("GW_PROBE_TIMEOUT_SEC", 5)) * time.Second,
		JobRetention:        time.Duration(envIntOrDefault("GW_JOB_RETENTION_SEC", 3600)) * time.Second,
		OpenAITunnelID:      strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_ID")),
		OpenAITunnelAPIKey:  strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_API_KEY")),
		OpenAITunnelOrgID:   strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_ORG_ID")),
		OpenAITunnelBaseURL: strings.TrimSpace(os.Getenv("GW_OPENAI_TUNNEL_BASE_URL")),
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
	return cfg, nil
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
