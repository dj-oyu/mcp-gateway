package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type StdioServerConfig struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
}

type Config struct {
	PublicAddr         string
	InternalAddr       string
	IssuerURL          string
	DBPath             string
	GoogleClientID     string
	GoogleClientSecret string
	AllowedGoogleSub   string
	InternalToken      string
	ProbeTimeout       time.Duration
	JobRetention       time.Duration
	StdioServers       []StdioServerConfig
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
		ProbeTimeout:       time.Duration(envIntOrDefault("GW_PROBE_TIMEOUT_SEC", 5)) * time.Second,
		JobRetention:       time.Duration(envIntOrDefault("GW_JOB_RETENTION_SEC", 3600)) * time.Second,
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
	if rawStdio := strings.TrimSpace(os.Getenv("GW_STDIO_SERVERS")); rawStdio != "" {
		if err := json.Unmarshal([]byte(rawStdio), &cfg.StdioServers); err != nil {
			return Config{}, fmt.Errorf("invalid GW_STDIO_SERVERS JSON: %w", err)
		}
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
