package config

import (
	"strings"
	"testing"
	"time"
)

func TestNtfySettings(t *testing.T) {
	const secret = "SECRET-topic"
	for name, c := range map[string]struct {
		env map[string]string
		ok  bool
	}{
		"off":              {map[string]string{}, true},
		"on":               {map[string]string{"GW_NTFY_TOPIC_URGENT": secret, "GW_NTFY_TOPIC_NORMAL": "b", "GW_NTFY_URL": "http://127.0.0.1:1/"}, true},
		"one topic":        {map[string]string{"GW_NTFY_TOPIC_URGENT": secret}, false},
		"bad topic":        {map[string]string{"GW_NTFY_TOPIC_URGENT": secret + "/x", "GW_NTFY_TOPIC_NORMAL": "b"}, false},
		"topic in url":     {map[string]string{"GW_NTFY_TOPIC_URGENT": secret, "GW_NTFY_TOPIC_NORMAL": "b", "GW_NTFY_URL": "https://ntfy.sh/" + secret}, false},
		"url without host": {map[string]string{"GW_NTFY_TOPIC_URGENT": secret, "GW_NTFY_TOPIC_NORMAL": "b", "GW_NTFY_URL": "ntfy.sh"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, k := range []string{"GW_ISSUER_URL", "GW_GOOGLE_CLIENT_ID", "GW_GOOGLE_CLIENT_SECRET", "GW_ALLOWED_GOOGLE_SUB"} {
				t.Setenv(k, "x")
			}
			for _, k := range []string{"GW_NTFY_URL", "GW_NTFY_TOPIC_URGENT", "GW_NTFY_TOPIC_NORMAL", "GW_NTFY_TOKEN", "GW_ATTENTION_PUSH_AFTER_SEC", "GW_ATTENTION_STALE_SEC", "GW_OPENAI_TUNNEL_ID", "GW_OPENAI_TUNNEL_API_KEY"} {
				t.Setenv(k, c.env[k])
			}
			cfg, err := LoadFromEnv()
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok=%v", err, c.ok)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Fatalf("topic leaked: %v", err)
			}
			if err == nil && (cfg.AttentionPushAfter != time.Minute || cfg.AttentionStale != 2*time.Hour) {
				t.Fatalf("push after = %v, stale = %v", cfg.AttentionPushAfter, cfg.AttentionStale)
			}
		})
	}
}

func TestInternalURL(t *testing.T) {
	for _, c := range []struct{ given, addr, want string }{
		{"", "100.64.0.1:9780", "http://100.64.0.1:9780"},
		{"", "[fd7a::1]:9780", "http://[fd7a::1]:9780"},
		{"", "0.0.0.0:9780", ""},
		{"", ":9780", ""},
		{"", "127.0.0.1:9090", ""},
		{" http://gw:9780/ ", "127.0.0.1:9090", "http://gw:9780"},
		{"http://gw:9780/x", ":1", "error"},
		{"http://a'; rm -rf ~; '", ":1", "error"},
		{"gw:9780", ":1", "error"},
	} {
		got, err := internalURL(c.given, c.addr)
		if err != nil {
			got = "error"
		}
		if got != c.want {
			t.Errorf("%q %q: %q, want %q", c.given, c.addr, got, c.want)
		}
	}
}

func TestMailboxPeers(t *testing.T) {
	for in, want := range map[string]string{
		"muse":           "muse",
		" muse , pi-2, ": "muse|pi-2",
		",":              "",
		"claude":         "error",
		"human":          "error",
		"admin":          "error",
		"kanrinin-san":   "error",
		"grok-bot":       "grok-bot",
		"muse,muse":      "error",
		"Muse":           "error",
		"a b":            "error",
	} {
		peers, err := mailboxPeers(in)
		got := strings.Join(peers, "|")
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
