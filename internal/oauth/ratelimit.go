package oauth

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RateLimiter is a bounded in-memory fixed-window limiter (per-IP + global)
// that sheds CT-log scanner bursts before any SQLite or OIDC work runs.
type RateLimiter struct {
	mu           sync.Mutex
	perIPMax     int
	globalMax    int
	window       time.Duration
	now          func() time.Time
	globalStart  time.Time
	globalCount  int
	perIP        map[string]ipBucket
}

type ipBucket struct {
	start time.Time
	count int
}

func NewRateLimiter(perIPMax, globalMax int, window time.Duration, clock func() time.Time) *RateLimiter {
	if clock == nil {
		clock = time.Now
	}
	return &RateLimiter{
		perIPMax:  perIPMax,
		globalMax: globalMax,
		window:    window,
		now:       clock,
		perIP:     make(map[string]ipBucket),
	}
}

func (rl *RateLimiter) Allow(r *http.Request) bool {
	if rl == nil {
		return true
	}
	now := rl.now()
	ip := clientIP(r)

	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.globalStart) >= rl.window {
		rl.globalStart = now
		rl.globalCount = 0
	}
	if rl.globalCount >= rl.globalMax {
		return false
	}

	// Keep IP map bounded even under distributed bot scans.
	if len(rl.perIP) >= 256 {
		for k, b := range rl.perIP {
			if now.Sub(b.start) >= rl.window {
				delete(rl.perIP, k)
			}
		}
		if len(rl.perIP) >= 256 {
			rl.perIP = make(map[string]ipBucket)
		}
	}

	b := rl.perIP[ip]
	if now.Sub(b.start) >= rl.window {
		b = ipBucket{start: now, count: 0}
	}
	if b.count >= rl.perIPMax {
		return false
	}
	b.count++
	rl.perIP[ip] = b
	rl.globalCount++
	return true
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			return strings.TrimSpace(first)
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
