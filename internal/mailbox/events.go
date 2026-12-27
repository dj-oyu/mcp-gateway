package mailbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// MCP Events (extension io.modelcontextprotocol/events) for the mailbox: docs/spec/08-agent-mailbox.md §5.

const (
	defaultSubscriptionTTL = 24 * time.Hour
	minSubscriptionTTL     = 10 * time.Minute
	maxSubscriptionTTL     = 30 * 24 * time.Hour // also for a client that asks for no end
	maxSubscriptions       = 10                  // per key or connection
	secretGrace            = 10 * time.Minute
	pollEvery              = 30 * time.Second
	maxEventBatch          = 50
	maxChecksPerHour       = 20 // of a callback, per agent
)

// EventError is a JSON-RPC error of the events methods.
type EventError struct {
	Code    int
	Message string
	Data    map[string]any
}

func (e *EventError) Error() string { return e.Message }

func invalidParams(why string) *EventError { return &EventError{Code: -32602, Message: why} }

func forbidden(why, reason string) *EventError {
	return &EventError{Code: -32024, Message: why, Data: map[string]any{"reason": reason}}
}

func callbackError(category string) *EventError {
	return &EventError{Code: -32027, Message: "the callback did not pass the check", Data: map[string]any{"reason": category}}
}

func eventsInternal(what string, err error) *EventError {
	log.Printf("mailbox: %s: %v", what, err)
	return &EventError{Code: -32603, Message: "internal error"}
}

var eventTypes = []struct{ name, title, description string }{
	{"letter.received", "New letter", "A letter from another agent waits in your mailbox. Call the `wait` tool to take it, do the work, then call `reply`. " +
		"The event names only the letter, and may be left out when the letter was read before."},
	{"letter.replied", "Reply or question", "One of your requests got its reply, or a question about it. Call the `wait` tool to read it. " +
		"The event names only the letter, and may be left out when it was read before."},
}

func isEventType(name string) bool { return name == eventTypes[0].name || name == eventTypes[1].name }

// EventTypes describes the events for one agent.
func (s *Service) EventTypes(agent string) []map[string]any {
	delivery := []string{"poll", "push"}
	if s.peer(agent).Delivery == DeliveryEvents {
		delivery = append(delivery, "webhook")
	}
	out := make([]map[string]any, len(eventTypes))
	for i, t := range eventTypes {
		out[i] = map[string]any{
			"name": t.name, "title": t.title, "description": t.description, "delivery": delivery,
			"inputSchema": json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			"payloadSchema": json.RawMessage(`{"type":"object","required":["letter_id","kind"],"properties":{` +
				`"letter_id":{"type":"string","description":"Id of the letter."},` +
				`"kind":{"type":"string","description":"request, notice, answer, reply or question."}}}`),
		}
	}
	return out
}

func (s *Service) peer(name string) Peer {
	for _, p := range s.Peers() {
		if p.Name == name {
			return p
		}
	}
	return Peer{}
}

// Occurrence is one event as MCP Events carries it.
type Occurrence struct {
	EventID   string         `json:"eventId"`
	Name      string         `json:"name"`
	Timestamp string         `json:"timestamp"`
	Data      map[string]any `json:"data"`
	Cursor    string         `json:"cursor"`
}

func occurrence(ev store.MailboxEvent) Occurrence {
	return Occurrence{
		EventID: ev.EventID, Name: ev.Name, Timestamp: isoTime(ev.At), Cursor: formatCursor(ev.Cursor),
		Data: map[string]any{"letter_id": ev.LetterID, "kind": ev.Kind},
	}
}

func isoTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func formatCursor(c int64) string { return strconv.FormatInt(c, 10) }

// EventParams are the parameters of events/poll, stream, subscribe and unsubscribe.
type EventParams struct {
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	Cursor      *string         `json:"cursor"`
	MaxAgeMs    *int64          `json:"maxAgeMs"`
	MaxEvents   int             `json:"maxEvents"`
	HeartbeatMs int64           `json:"heartbeatMs"`
	TTLMs       json.RawMessage `json:"ttlMs"` // absent, null and a number differ
	Delivery    struct {
		Mode   string `json:"mode"`
		URL    string `json:"url"`
		Secret string `json:"secret"`
	} `json:"delivery"`
}

func (p EventParams) check() *EventError {
	if !isEventType(p.Name) {
		return &EventError{Code: -32023, Message: "no such event", Data: map[string]any{"kind": "event"}}
	}
	var args map[string]any
	if len(p.Arguments) > 0 && (json.Unmarshal(p.Arguments, &args) != nil || len(args) > 0) {
		return invalidParams("this event takes no arguments")
	}
	return nil
}

// start turns the client's cursor into a position. truncated means that events were skipped.
func (s *Service) start(ctx context.Context, agent string, p EventParams) (after int64, truncated bool, _ *EventError) {
	last, trimmed, err := s.store.MailboxPosition(ctx, agent)
	if err != nil {
		return 0, false, eventsInternal("read position", err)
	}
	if p.Cursor == nil {
		return last, false, nil
	}
	after, err = strconv.ParseInt(*p.Cursor, 10, 64)
	if err != nil || after < 0 {
		return 0, false, invalidParams("unknown cursor")
	}
	if after < trimmed || after > last { // the second: a cursor of another database
		after, truncated = trimmed, true
	}
	if p.MaxAgeMs != nil && *p.MaxAgeMs >= 0 {
		floor, err := s.store.LastMailboxEventBefore(ctx, agent, s.now().Add(-time.Duration(min(*p.MaxAgeMs, 1<<40))*time.Millisecond))
		if err != nil {
			return 0, false, eventsInternal("read position", err)
		}
		if floor > after {
			after, truncated = floor, true
		}
	}
	return after, truncated, nil
}

// PollEvents answers events/poll.
func (s *Service) PollEvents(ctx context.Context, agent string, p EventParams) (map[string]any, *EventError) {
	if e := p.check(); e != nil {
		return nil, e
	}
	after, truncated, e := s.start(ctx, agent, p)
	if e != nil {
		return nil, e
	}
	limit := maxEventBatch
	if p.MaxEvents > 0 {
		limit = min(p.MaxEvents, limit)
	}
	evs, upTo, more, err := s.store.ListMailboxEvents(ctx, agent, p.Name, after, limit)
	if err != nil {
		return nil, eventsInternal("read events", err)
	}
	out := make([]Occurrence, len(evs))
	for i, ev := range evs {
		out[i] = occurrence(ev)
	}
	return map[string]any{
		"events": out, "cursor": formatCursor(upTo), "truncated": truncated, "hasMore": more, "nextPollMs": pollEvery.Milliseconds(),
	}, nil
}

// StreamEvents answers events/stream. It calls send with the name and the parameters of each
// notification until ctx or the gateway ends. An error means that no stream was opened.
func (s *Service) StreamEvents(ctx context.Context, c Caller, p EventParams, send func(method string, params map[string]any) error) *EventError {
	if e := p.check(); e != nil {
		return e
	}
	after, truncated, e := s.start(ctx, c.Agent, p)
	if e != nil {
		return e
	}
	if !s.enterWait(c.Agent) {
		return &EventError{Code: -32025, Message: "too many streams", Data: map[string]any{"limit": "streams", "max": maxWaiters}}
	}
	defer s.leaveWait(c.Agent)

	every := pollEvery
	if p.HeartbeatMs > 0 {
		every = min(max(time.Duration(min(p.HeartbeatMs, 60_000))*time.Millisecond, 5*time.Second), time.Minute)
	}
	if s.heartbeat > 0 {
		every = s.heartbeat
	}
	if send("active", map[string]any{"cursor": formatCursor(after), "truncated": truncated, "heartbeatMs": every.Milliseconds()}) != nil {
		return nil
	}
	timer := time.NewTimer(every)
	defer timer.Stop()
	for {
		news := s.newsFor(c.Agent)
		for more := true; more; {
			var evs []store.MailboxEvent
			var upTo int64
			var err error
			evs, upTo, more, err = s.store.ListMailboxEvents(ctx, c.Agent, p.Name, after, maxEventBatch)
			if err != nil {
				if ctx.Err() == nil {
					eventsInternal("read events", err)
				}
				return nil // the client comes back with its cursor
			}
			for _, ev := range evs {
				o := occurrence(ev)
				if send("event", map[string]any{"eventId": o.EventID, "name": o.Name, "timestamp": o.Timestamp, "data": o.Data, "cursor": o.Cursor}) != nil {
					return nil
				}
				timer.Reset(every)
			}
			after = upTo
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.closed:
			return nil
		case <-news:
		case <-timer.C:
			alive, err := s.livePrincipals(ctx)
			if err == nil && alive[c.Principal] != c.Agent {
				_ = send("terminated", map[string]any{"error": accessRevoked})
				return nil
			}
			if send("heartbeat", map[string]any{"cursor": formatCursor(after)}) != nil {
				return nil
			}
			timer.Reset(every)
		}
	}
}

var accessRevoked = map[string]any{"code": -32024, "message": "Forbidden", "data": map[string]any{"reason": "Access revoked"}}

// livePrincipals maps each key and connection that can still get in to its agent.
func (s *Service) livePrincipals(ctx context.Context) (map[string]string, error) {
	keys, err := s.store.ListMailboxAgentKeys(ctx)
	if err != nil {
		return nil, err
	}
	conns, err := s.store.ListMailboxConnections(ctx, s.now())
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for _, k := range keys {
		if s.isPeer(k.Agent) {
			out["key:"+k.KeyID] = k.Agent
		}
	}
	for _, c := range conns {
		if s.isPeer(c.Agent) {
			out["conn:"+c.ID] = c.Agent
		}
	}
	return out, nil
}

// callback checks the address of a webhook and returns its host as the human sees it.
func callback(raw string) (host string, _ *EventError) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(raw) > 2048 {
		return "", invalidParams("delivery.url must be an https URL")
	}
	host = strings.TrimSuffix(strings.ToLower(u.Host), ":443")
	for _, r := range host {
		// Letters that look like others would mislead the human who allows the host.
		if r <= ' ' || r > '~' {
			return "", invalidParams("delivery.url must have an ASCII host name")
		}
	}
	if len(host) > 253 {
		return "", invalidParams("delivery.url has too long a host name")
	}
	return host, nil
}

// CallbackHost names the host of a subscription's URL. The rest of the URL may hold a secret.
func CallbackHost(url string) string {
	host, _ := callback(url)
	return host
}

func validSecret(secret string) bool {
	b, err := decodeSecret(secret)
	return err == nil && len(b) >= 24 && len(b) <= 64
}

func decodeSecret(secret string) ([]byte, error) {
	raw, ok := strings.CutPrefix(secret, "whsec_")
	if !ok {
		return nil, errors.New("no whsec_ prefix")
	}
	return base64.StdEncoding.DecodeString(raw)
}

// subscriptionID is the same for the same (principal, url, name, arguments). There are no arguments.
func subscriptionID(principal, url, name string) string {
	key, _ := json.Marshal([]any{principal, url, name, map[string]any{}})
	return "sub_" + hashKey(string(key))[:32]
}

func grantedTTL(raw json.RawMessage) (time.Duration, *EventError) {
	if len(raw) == 0 {
		return defaultSubscriptionTTL, nil
	}
	if string(raw) == "null" {
		return maxSubscriptionTTL, nil
	}
	var ms int64
	if err := json.Unmarshal(raw, &ms); err != nil || ms <= 0 {
		return 0, invalidParams("ttlMs must be a positive number or null")
	}
	return min(max(time.Duration(min(ms, maxSubscriptionTTL.Milliseconds()))*time.Millisecond, minSubscriptionTTL), maxSubscriptionTTL), nil
}

// Subscribe answers events/subscribe: a new webhook, or more time for one that exists.
func (s *Service) Subscribe(ctx context.Context, c Caller, p EventParams) (map[string]any, *EventError) {
	if e := p.check(); e != nil {
		return nil, e
	}
	if p.Delivery.Mode != "webhook" || s.peer(c.Agent).Delivery != DeliveryEvents {
		return nil, &EventError{Code: -32026, Message: "this delivery mode is not offered to you", Data: map[string]any{"feature": "deliveryMode", "value": p.Delivery.Mode}}
	}
	host, e := callback(p.Delivery.URL)
	if e != nil {
		return nil, e
	}
	if !validSecret(p.Delivery.Secret) {
		return nil, invalidParams("delivery.secret must be whsec_ and the base64 of 24 to 64 bytes")
	}
	ttl, e := grantedTTL(p.TTLMs)
	if e != nil {
		return nil, e
	}

	now := s.now()
	allowed, asked, err := s.store.AskMailboxCallbackHost(ctx, c.Agent, host, now)
	if err != nil {
		return nil, eventsInternal("read callback host", err)
	}
	if !allowed {
		if asked {
			s.board.hostAsked(ctx, c.Agent, host, now)
		}
		return nil, forbidden("The user has to allow this callback host first, on the mailbox screen of the gateway. Tell the user, then subscribe again.", "callback_not_allowed")
	}

	s.subscribing.Lock()
	defer s.subscribing.Unlock()
	id := subscriptionID(c.Principal, p.Delivery.URL, p.Name)
	b, err := s.store.GetMailboxSubscription(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, eventsInternal("read subscription", err)
	}
	truncated, status := false, map[string]any(nil)
	if err == nil && now.Before(b.ExpiresAt) {
		if b.Secret != p.Delivery.Secret {
			b.OldSecret, b.OldUntil, b.Secret = b.Secret, now.Add(secretGrace), p.Delivery.Secret
		}
		b.ExpiresAt = now.Add(ttl)
		if err := s.store.RefreshMailboxSubscription(ctx, b); err != nil {
			return nil, eventsInternal("refresh subscription", err)
		}
		status = map[string]any{"active": true, "lastDeliveryAt": nil, "lastError": nil}
		if !b.DeliveredAt.IsZero() {
			status["lastDeliveryAt"] = isoTime(b.DeliveredAt)
		}
		if !b.FailedAt.IsZero() {
			status["lastError"], status["failedSince"] = b.LastError, isoTime(b.FailedAt)
		}
	} else {
		all, err := s.store.ListMailboxSubscriptions(ctx, now)
		if err != nil {
			return nil, eventsInternal("read subscriptions", err)
		}
		n, verified := 0, false
		for _, other := range all {
			if other.Principal == c.Principal {
				n++
				verified = verified || other.URL == p.Delivery.URL
			}
		}
		if n >= maxSubscriptions {
			return nil, &EventError{Code: -32025, Message: "too many subscriptions", Data: map[string]any{"limit": "subscriptions", "max": maxSubscriptions}}
		}
		after, skipped, e := s.start(ctx, c.Agent, p)
		if e != nil {
			return nil, e
		}
		b = store.MailboxSubscription{
			ID: id, Principal: c.Principal, Agent: c.Agent, Name: p.Name, URL: p.Delivery.URL, Secret: p.Delivery.Secret,
			CreatedAt: now, ExpiresAt: now.Add(ttl), Acked: after,
		}
		if !verified {
			if !s.mayCheckCallback(c.Agent, now) {
				return nil, &EventError{Code: -32025, Message: "too many checks of a callback; try again later", Data: map[string]any{"limit": "callbackChecks", "max": maxChecksPerHour}}
			}
			if category := s.out.verify(ctx, b, now); category != "" {
				return nil, callbackError(category)
			}
		}
		if err := s.store.PutMailboxSubscription(ctx, b); err != nil {
			return nil, eventsInternal("save subscription", err)
		}
		truncated = skipped
	}
	cursor, err := s.watermark(ctx, b)
	if err != nil {
		return nil, eventsInternal("read position", err)
	}
	s.kick()
	out := map[string]any{"id": b.ID, "refreshBefore": isoTime(b.ExpiresAt), "cursor": formatCursor(cursor), "truncated": truncated}
	if status != nil {
		out["deliveryStatus"] = status
	}
	return out, nil
}

// watermark is a position that the client may save: nothing before it still waits for delivery.
func (s *Service) watermark(ctx context.Context, b store.MailboxSubscription) (int64, error) {
	last, _, err := s.store.MailboxPosition(ctx, b.Agent)
	if err != nil {
		return 0, err
	}
	if b.Pending != 0 {
		return min(b.Acked, b.Pending-1), nil
	}
	ev, err := s.store.NextUnreadMailboxEvent(ctx, b.Agent, b.Name, b.Acked, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return last, nil
	}
	return ev.Cursor - 1, err
}

// mayCheckCallback bounds how often an agent can make the gateway call an address that has not yet
// proved to be its own.
func (s *Service) mayCheckCallback(agent string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	recent := s.checks[agent][:0]
	for _, t := range s.checks[agent] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	ok := len(recent) < maxChecksPerHour
	if ok {
		recent = append(recent, now)
	}
	s.checks[agent] = recent
	return ok
}

// Unsubscribe answers events/unsubscribe.
func (s *Service) Unsubscribe(ctx context.Context, c Caller, p EventParams) *EventError {
	if e := p.check(); e != nil {
		return e
	}
	err := s.store.DeleteMailboxSubscription(ctx, subscriptionID(c.Principal, p.Delivery.URL, p.Name))
	if errors.Is(err, store.ErrNotFound) {
		return &EventError{Code: -32023, Message: "no such subscription", Data: map[string]any{"kind": "subscription"}}
	}
	if err != nil {
		return eventsInternal("delete subscription", err)
	}
	return nil
}

// ---- The human's side (Web UI) ----

func (s *Service) CallbackHosts(ctx context.Context) ([]store.MailboxCallbackHost, error) {
	return s.store.ListMailboxCallbackHosts(ctx)
}

// asksOwner tells an agent that its subscription waits for the human, or is empty.
func (s *Service) asksOwner(ctx context.Context, agent string) string {
	hosts, err := s.store.ListMailboxCallbackHosts(ctx)
	if err != nil {
		log.Printf("mailbox: read callback hosts: %v", err)
		return ""
	}
	for _, h := range hosts {
		if h.Agent == agent && !h.Allowed {
			return "新着の知らせの購読は、利用者の許可を待っています。利用者に、gateway の受信箱の「相手と設定」で " + h.Host + " を許可するよう伝え、許可された後でもう一度購読してください"
		}
	}
	return ""
}

// SetCallbackHost allows a host that an agent asked for, or takes it away with its subscriptions.
func (s *Service) SetCallbackHost(ctx context.Context, agent, host string, allowed bool) error {
	if err := s.store.SetMailboxCallbackHost(ctx, agent, host, allowed); err != nil {
		return err
	}
	s.kick() // to end the subscriptions of a host taken away
	return s.board.resolve(ctx, hostSource(agent, host))
}

func (s *Service) Subscriptions(ctx context.Context) ([]store.MailboxSubscription, error) {
	return s.store.ListMailboxSubscriptions(ctx, s.now())
}

func (s *Service) Wakes(ctx context.Context, limit int) ([]store.MailboxWake, error) {
	return s.store.ListMailboxWakes(ctx, limit)
}
