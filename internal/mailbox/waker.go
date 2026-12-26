package mailbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const wakeTick = 5 * time.Second

// retryAfter is how long to wait after each failed try of a webhook. After the last one the event is
// given up; the letter stays, and the agent's own check finds it.
var retryAfter = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// Outcomes of a wake.
const (
	wakeSending = "sending"
	wakeOK      = "ok"
	wakeGone    = "gone" // the receiver wants this one no more
)

// RunWaker starts agents that have something unread, until ctx ends. It is one worker: requests go
// out one after another, so the limits per agent hold.
func (s *Service) RunWaker(ctx context.Context) {
	t := time.NewTicker(wakeTick)
	defer t.Stop()
	for {
		if err := s.WakeAgents(ctx); err != nil && ctx.Err() == nil {
			log.Printf("mailbox: wake: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kicked:
		}
	}
}

func (s *Service) kick() {
	select {
	case s.kicked <- struct{}{}:
	default:
	}
}

// WakeAgents sends everything that is due now.
func (s *Service) WakeAgents(ctx context.Context) error {
	stopped, err := s.store.MailboxStoppedAt(ctx)
	if err != nil || !stopped.IsZero() {
		return err
	}
	subs, err := s.store.ListMailboxSubscriptions(ctx, s.now())
	if err != nil {
		return err
	}
	if len(subs) > 0 {
		alive, err := s.livePrincipals(ctx)
		if err != nil {
			return err
		}
		for _, b := range subs {
			if err := s.deliverTo(ctx, b, alive[b.Principal] == b.Agent); err != nil {
				return err
			}
		}
	}
	for _, p := range s.Peers() {
		if p.Delivery == DeliveryPost {
			if err := s.startPeer(ctx, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// mayWake applies the limits of the registration. An agent that is asking right now needs no wake.
func (s *Service) mayWake(ctx context.Context, p Peer) (ok bool, posted int64, err error) {
	s.mu.Lock()
	asking := s.waiting[p.Name] > 0
	s.mu.Unlock()
	now := s.now()
	n, last, posted, err := s.store.MailboxWakesSince(ctx, p.Name, now.Add(-24*time.Hour))
	return !asking && n < p.WakePerDay && now.Sub(last) >= p.WakeEvery, posted, err
}

// deliverTo sends the next unread event to one webhook, or tries the current one again.
func (s *Service) deliverTo(ctx context.Context, b store.MailboxSubscription, alive bool) error {
	host, _ := callback(b.URL)
	allowed, err := s.store.MailboxCallbackAllowed(ctx, b.Agent, host)
	if err != nil {
		return err
	}
	p := s.peer(b.Agent)
	if !alive || !allowed || p.Delivery != DeliveryEvents {
		if allowed {
			body, _ := json.Marshal(map[string]any{"type": "terminated", "error": accessRevoked})
			s.out.webhook(ctx, b, "msg_terminated_"+rand.Text(), body, s.now())
		}
		log.Printf("mailbox: subscription %s of %s ended", b.ID, b.Agent)
		return s.store.DeleteMailboxSubscription(ctx, b.ID)
	}
	now := s.now()
	if now.Before(b.NextTry) {
		return nil
	}
	ev, err := s.store.NextUnreadMailboxEvent(ctx, b.Agent, b.Name, b.Acked, now)
	if errors.Is(err, store.ErrNotFound) {
		if b.Pending == 0 {
			return nil
		}
		// The agent found the letter by itself while we were trying.
		b.Acked, b.Pending, b.MessageID, b.Tries, b.NextTry = b.Pending, 0, "", 0, time.Time{}
		return s.store.UpdateMailboxDelivery(ctx, b)
	}
	if err != nil {
		return err
	}
	var wake int64
	if ev.Cursor != b.Pending {
		ok, _, err := s.mayWake(ctx, p)
		if err != nil || !ok {
			return err
		}
		if wake, err = s.store.AddMailboxWake(ctx, store.MailboxWake{
			Agent: b.Agent, Via: DeliveryEvents, Cursor: ev.Cursor, LetterID: ev.LetterID, At: now, Outcome: wakeSending,
		}); err != nil {
			return err
		}
		b.Pending, b.MessageID, b.Tries, b.WakeSeq = ev.Cursor, "msg_"+rand.Text(), 0, wake
	}
	b.Tries++
	// Saved before it is sent: after a crash the same message goes out again under the same id.
	b.NextTry = now
	if err := s.store.UpdateMailboxDelivery(ctx, b); err != nil {
		return err
	}
	body, err := json.Marshal(occurrence(ev))
	if err != nil {
		return err
	}
	_, status, category := s.out.webhook(ctx, b, b.MessageID, body, now)
	if ctx.Err() != nil {
		return ctx.Err() // the gateway stops; the next start tries again
	}
	now = s.now()
	outcome, done := wakeOK, true
	switch {
	case category == "":
		b.DeliveredAt, b.FailedAt, b.LastError = now, time.Time{}, ""
	case status == http.StatusGone || status == http.StatusRequestEntityTooLarge:
		outcome = wakeGone
	default:
		outcome, b.LastError = category, category
		if b.FailedAt.IsZero() {
			b.FailedAt = now
		}
		if done = b.Tries > len(retryAfter); !done {
			b.NextTry = now.Add(retryAfter[b.Tries-1])
		}
		log.Printf("mailbox: webhook of %s: %s (try %d)", b.Agent, category, b.Tries)
	}
	seq := b.WakeSeq
	if done {
		b.Acked, b.Pending, b.MessageID, b.Tries, b.NextTry, b.WakeSeq = ev.Cursor, 0, "", 0, time.Time{}, 0
	}
	if err := s.store.SetMailboxWakeOutcome(ctx, seq, outcome); err != nil {
		return err
	}
	return s.store.UpdateMailboxDelivery(ctx, b)
}

// startPeer calls the start URL of a peer once for everything that is new. It never tries again: the
// service has nothing to tell a repeated call from a second one, and might do the work twice.
func (s *Service) startPeer(ctx context.Context, p Peer) error {
	ok, posted, err := s.mayWake(ctx, p)
	if err != nil || !ok {
		return err
	}
	ev, err := s.store.LastUnreadMailboxEvent(ctx, p.Name, posted, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if can, err := s.reachable(ctx, p.Name); err != nil || !can {
		return err // it could not read the letter
	}
	seq, err := s.store.AddMailboxWake(ctx, store.MailboxWake{
		Agent: p.Name, Via: DeliveryPost, Cursor: ev.Cursor, LetterID: ev.LetterID, At: s.now(), Outcome: wakeSending,
	})
	if err != nil {
		return err
	}
	outcome := wakeOK
	if category := s.out.start(ctx, p, ev); category != "" {
		outcome = category
		log.Printf("mailbox: start of %s: %s", p.Name, category)
	}
	return s.store.SetMailboxWakeOutcome(context.WithoutCancel(ctx), seq, outcome)
}
