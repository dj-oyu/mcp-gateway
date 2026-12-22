package attention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// Delivery rules of docs/spec/06-attention.md §7.
const (
	pollInterval   = 5 * time.Second
	repushAfter    = 30 * time.Minute
	clearWithin    = 24 * time.Hour
	requestTimeout = 20 * time.Second
	firstBackoff   = 10 * time.Second
	maxBackoff     = 15 * time.Minute
	maxAttempts    = 5 // `done` and clear only; urgent pushes go on while the item is open
)

// ntfy.sh allows 250 messages a day.
var deliveryLimits = store.AttentionDeliveryLimits{
	Total: 200, Low: 150, Lease: time.Minute, Postpone: maxBackoff,
}

type NtfyConfig struct {
	Store       *store.Store
	URL         string
	UrgentTopic string // secret: whoever knows a topic can read and write it
	NormalTopic string
	Token       string
	IssuerURL   string
	PushAfter   time.Duration
	Clock       func() time.Time
}

// Deliverer is the single worker that mirrors unresolved items to ntfy.
type Deliverer struct {
	cfg         NtfyConfig
	client      *http.Client
	now         func() time.Time
	pausedUntil time.Time
}

func NewDeliverer(cfg NtfyConfig) *Deliverer {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	cfg.IssuerURL = strings.TrimRight(cfg.IssuerURL, "/")
	return &Deliverer{
		cfg: cfg,
		now: clock,
		client: &http.Client{
			Timeout: requestTimeout,
			// Following a redirect could hand the topic to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Run delivers until ctx ends.
func (d *Deliverer) Run(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if err := d.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Printf("attention delivery: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick sends everything that is due now. Requests run one after another and outside any
// transaction, so a clear can never overtake a push.
func (d *Deliverer) Tick(ctx context.Context) error {
	if d.now().Before(d.pausedUntil) {
		return nil
	}
	if err := d.cfg.Store.PlanAttentionDeliveries(ctx, d.now(), store.AttentionDeliveryPlan{
		PushAfter: d.cfg.PushAfter, RepushAfter: repushAfter, ClearWithin: clearWithin,
	}); err != nil {
		return err
	}
	for !d.now().Before(d.pausedUntil) {
		job, ok, err := d.cfg.Store.ClaimAttentionDelivery(ctx, d.now(), deliveryLimits)
		if err != nil || !ok {
			return err
		}
		item, err := d.cfg.Store.GetAttentionItem(ctx, job.ItemID)
		if err != nil {
			return err
		}
		sendErr := d.send(ctx, job, item)
		if err := d.finish(ctx, job, item, sendErr); err != nil {
			return err
		}
	}
	return nil
}

// sendError is a failed attempt. Its text never contains the topic or the token.
type sendError struct {
	reason      string
	permanent   bool
	rateLimited bool
	retryAfter  time.Duration
}

func (e *sendError) Error() string { return e.reason }

func (d *Deliverer) finish(ctx context.Context, job store.AttentionDelivery, item store.AttentionItem, sendErr *sendError) error {
	state, next, reason := "sent", time.Time{}, ""
	if sendErr != nil {
		reason = sendErr.reason
		wait := firstBackoff
		for i := 1; i < job.Attempts && wait < maxBackoff; i++ {
			wait *= 3
		}
		wait = max(min(wait, maxBackoff), sendErr.retryAfter)
		state, next = "queued", d.now().Add(wait)
		if sendErr.rateLimited {
			d.pausedUntil = next
		}
		urgent := job.Step != "clear" && item.Kind != "done"
		if sendErr.permanent || (!urgent && job.Attempts >= maxAttempts) {
			state = "failed"
		}
		log.Printf("attention delivery: %s of item %s: %s (attempt %d, now %s)", job.Step, job.ItemID, reason, job.Attempts, state)
	}
	// Keep the outcome even when the gateway is stopping.
	return d.cfg.Store.FinishAttentionDelivery(context.WithoutCancel(ctx), job.ItemID, job.Step, state, next, reason)
}

var kindTitle = map[string]string{"blocked": "確認待ち", "failed": "失敗", "done": "完了"}

type ntfyMessage struct {
	Topic      string `json:"topic"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	Priority   int    `json:"priority"`
	Click      string `json:"click"`
	SequenceID string `json:"sequence_id"`
}

func (d *Deliverer) send(ctx context.Context, job store.AttentionDelivery, item store.AttentionItem) *sendError {
	topic, priority := d.cfg.UrgentTopic, 4
	if item.Kind == "done" {
		topic, priority = d.cfg.NormalTopic, 2
	}
	if job.Step == "clear" {
		return d.do(ctx, http.MethodPut, "/"+url.PathEscape(topic)+"/"+job.ItemID+"/clear", nil)
	}
	if job.Step == "repush" {
		priority = 5
	}
	// The title always says where to go, so the human answers in the right window.
	name := publicName(item.Event.Label, item.Event.SourceID)
	body, err := json.Marshal(ntfyMessage{
		Topic:      topic,
		Title:      name + ": " + kindTitle[item.Kind],
		Message:    item.Event.Text,
		Priority:   priority,
		Click:      d.cfg.IssuerURL + "/ui/attention?item=" + job.ItemID,
		SequenceID: job.ItemID,
	})
	if err != nil {
		return &sendError{reason: "encode message", permanent: true}
	}
	return d.do(ctx, http.MethodPost, "/", body)
}

func (d *Deliverer) do(ctx context.Context, method, path string, body []byte) *sendError {
	req, err := http.NewRequestWithContext(ctx, method, d.cfg.URL+path, bytes.NewReader(body))
	if err != nil {
		return &sendError{reason: "invalid ntfy request", permanent: true}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if d.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+d.cfg.Token)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		// url.Error carries the full URL, which contains the topic.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &sendError{reason: "ntfy unreachable: " + err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	out := &sendError{reason: fmt.Sprintf("ntfy answered HTTP %d", resp.StatusCode)}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		out.rateLimited = true
		out.retryAfter = retryAfter(resp.Header.Get("Retry-After"), d.now())
	case resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout:
		out.permanent = true
	}
	return out
}

// retryAfter reads both forms of the header and never waits longer than a day.
func retryAfter(v string, now time.Time) time.Duration {
	var wait time.Duration
	if secs, err := strconv.Atoi(v); err == nil {
		wait = time.Duration(min(secs, 86400)) * time.Second
	} else if at, err := http.ParseTime(v); err == nil {
		wait = at.Sub(now)
	}
	return min(max(wait, 0), 24*time.Hour)
}
