// Package attention receives "a human is needed" notifications and keeps the single list of
// what is unresolved. See docs/spec/06-attention.md. It depends on internal/store only.
package attention

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// ErrDeviceName explains what a device may be called.
var ErrDeviceName = errors.New("機器名は小文字の英数字と - _ の 32 文字以内にしてください")

const (
	nodePrincipal     = "node"
	deviceTokenPrefix = "mgd_"
	maxDeviceRequest  = 8 * 1024
	maxNodeRequest    = 512 * 1024 // 64 KiB of body can grow about sixfold through JSON escapes
	maxRejections     = 100

	receiveWindow   = time.Hour
	devicePerWindow = 120
	nodePerWindow   = 1200 // per PC: one node agent relays every session on it
)

// DoneExpiry is how long an unread result stays on the list.
const DoneExpiry = 72 * time.Hour

type Config struct {
	Store         *store.Store
	InternalToken string
	StaleAfter    time.Duration // silence after which a running source is shown as unknown
	Clock         func() time.Time
}

// Service is the entrance for notifications.
type Service struct {
	store         *store.Store
	internalToken string
	now           func() time.Time
	staleAfter    time.Duration
	limiter       *limiter

	mu         sync.Mutex
	rejections []Rejection        // newest last
	pairings   map[string]pairing // by display name
}

func New(cfg Config) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{
		store:         cfg.Store,
		internalToken: cfg.InternalToken,
		now:           clock,
		staleAfter:    cfg.StaleAfter,
		pairings:      make(map[string]pairing),
		limiter:       newLimiter(receiveWindow),
	}
}

// Receipt is the answer to an accepted notification.
type Receipt struct {
	ID       string    `json:"id"`
	Result   string    `json:"result"` // accepted | accepted_with_warnings
	Warnings []Warning `json:"warnings"`
}

// Rejection is a refused notification from an authenticated sender. The content is not kept.
type Rejection struct {
	Principal string
	Reason    string
	At        time.Time // most recent
	Count     int
}

// Rejections returns recent refusals, newest first.
func (s *Service) Rejections() []Rejection {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Rejection, 0, len(s.rejections))
	for i := len(s.rejections) - 1; i >= 0; i-- {
		out = append(out, s.rejections[i])
	}
	return out
}

// reject remembers a refusal in RAM. Repeats are counted, so a looping sender cannot push the
// others out of the list.
func (s *Service) reject(principal string, r *Rejected) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := Rejection{Principal: principal, Reason: r.Reason, At: s.now(), Count: 1}
	for i, old := range s.rejections {
		if old.Principal == principal && old.Reason == r.Reason {
			entry.Count += old.Count
			s.rejections = append(s.rejections[:i], s.rejections[i+1:]...)
			break
		}
	}
	s.rejections = append(s.rejections, entry)
	if extra := len(s.rejections) - maxRejections; extra > 0 {
		s.rejections = s.rejections[extra:]
	}
}

// sender is an authenticated origin. A nil source means the message itself names it.
type sender struct {
	principal string
	source    *Source
}

// ingest validates, repairs and records one message. The error is *Rejected for anything that
// is the sender's fault.
func (s *Service) ingest(ctx context.Context, from sender, raw []byte) (Receipt, error) {
	now := s.now()
	in, rej := parseFields(raw)
	if rej != nil {
		return Receipt{}, rej
	}
	n := &normalizer{in: in, now: now}

	limitKey, limit := from.principal, devicePerWindow
	var src Source
	if from.source != nil {
		src = *from.source
	} else {
		if src, rej = n.source(); rej != nil {
			return Receipt{}, rej
		}
		delete(in, "source")
		limitKey, limit = from.principal+":"+src.Node, nodePerWindow
	}
	ev, rej := n.event()
	if rej != nil {
		return Receipt{}, rej
	}
	if wait := s.limiter.take(limitKey, limit, now); wait > 0 {
		return Receipt{}, &Rejected{Status: http.StatusTooManyRequests, Reason: "送信回数の上限を超えました", RetryAfter: wait}
	}

	ev.Principal, ev.SourceID, ev.Label = from.principal, src.id(), src.Label
	if len(n.warnings) > 0 {
		b, err := json.Marshal(n.warnings)
		if err != nil {
			return Receipt{}, err
		}
		ev.WarningsJSON = string(b)
	}
	res, err := s.store.RecordAttentionEvent(ctx, ev, now)
	if errors.Is(err, store.ErrAttentionOwner) {
		return Receipt{}, &Rejected{Status: http.StatusForbidden, Reason: "この source は別の送り手が使っています"}
	}
	if err != nil {
		return Receipt{}, fmt.Errorf("record attention event: %w", err)
	}

	// Built from the stored event, so a resend gets the first answer again.
	out := Receipt{ID: res.Event.EventID, Result: "accepted", Warnings: []Warning{}}
	if err := json.Unmarshal([]byte(res.Event.WarningsJSON), &out.Warnings); err != nil {
		return Receipt{}, fmt.Errorf("stored warnings: %w", err)
	}
	if len(out.Warnings) > 0 {
		out.Result = "accepted_with_warnings"
	}
	return out, nil
}

// IssueDeviceToken creates the credential of one device. The raw token is returned only here.
func (s *Service) IssueDeviceToken(ctx context.Context, name string) (string, error) {
	if !nameRe.MatchString(name) {
		return "", ErrDeviceName
	}
	return s.createToken(ctx, deviceTokenPrefix, store.AttentionToken{Kind: "device", Name: name})
}

func (s *Service) createToken(ctx context.Context, prefix string, t store.AttentionToken) (string, error) {
	raw := prefix + randomHex(32)
	t.TokenHash, t.TokenID, t.CreatedAt = hashToken(raw), randomHex(8), s.now()
	if err := s.store.CreateAttentionToken(ctx, t); err != nil {
		return "", err
	}
	return raw, nil
}

// --- HTTP ---

func (s *Service) RegisterPublicRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /notify", s.handleNotify)
	s.registerDisplayRoutes(mux)
}

func (s *Service) RegisterInternalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/attention/events", s.handleNodeEvent)
}

func bearer(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return tok
}

// handleNotify is reachable from the internet. Unauthenticated requests cost at most one indexed
// read and never touch shared limits, so a flood cannot lock a real device out.
func (s *Service) handleNotify(w http.ResponseWriter, r *http.Request) {
	tok := bearer(r)
	if !strings.HasPrefix(tok, deviceTokenPrefix) || len(tok) != len(deviceTokenPrefix)+64 {
		writeError(w, http.StatusUnauthorized, "機器トークンが必要です")
		return
	}
	dev, err := s.store.FindAttentionToken(r.Context(), hashToken(tok), "device", s.now())
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "機器トークンが必要です")
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	s.receive(w, r, maxDeviceRequest, sender{
		principal: "device:" + dev.Name,
		source:    &Source{Node: "device", Client: dev.Name, Session: "main", Label: dev.Name},
	})
}

// handleNodeEvent accepts events relayed by node agents. Without GW_INTERNAL_TOKEN it stays closed.
func (s *Service) handleNodeEvent(w http.ResponseWriter, r *http.Request) {
	if s.internalToken == "" {
		writeError(w, http.StatusForbidden, "GW_INTERNAL_TOKEN が未設定のため受け付けません")
		return
	}
	if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.internalToken)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s.receive(w, r, maxNodeRequest, sender{principal: nodePrincipal})
}

func (s *Service) receive(w http.ResponseWriter, r *http.Request, limit int64, from sender) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var out Receipt
	if err == nil {
		out, err = s.ingest(r.Context(), from, raw)
	} else if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
		err = &Rejected{Status: http.StatusRequestEntityTooLarge, Reason: fmt.Sprintf("全体を %d KiB 以内にしてください", limit/1024)}
	} else {
		err = badRequest("本文を最後まで受信できませんでした")
	}

	var rej *Rejected
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, out)
	case errors.As(err, &rej):
		s.reject(from.principal, rej)
		if rej.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int((rej.RetryAfter+time.Second-1)/time.Second)))
		}
		writeError(w, rej.Status, rej.Reason)
	default:
		writeInternalError(w, err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, reason string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, status, map[string]string{"result": "rejected", "error": reason})
}

func writeInternalError(w http.ResponseWriter, err error) {
	log.Printf("attention: %v", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// limiter counts per key in fixed windows. Keys come from authenticated senders only.
type limiter struct {
	mu      sync.Mutex
	window  time.Duration
	buckets map[string]bucket
}

type bucket struct {
	start time.Time
	count int
}

func newLimiter(window time.Duration) *limiter {
	return &limiter{window: window, buckets: make(map[string]bucket)}
}

// take consumes one slot, or returns how long to wait.
func (l *limiter) take(key string, limit int, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok || now.Sub(b.start) >= l.window {
		for k, old := range l.buckets {
			if now.Sub(old.start) >= l.window {
				delete(l.buckets, k)
			}
		}
		b = bucket{start: now}
	}
	if b.count >= limit {
		return b.start.Add(l.window).Sub(now)
	}
	b.count++
	l.buckets[key] = b
	return 0
}
