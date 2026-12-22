package talk

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	pollFor      = 25 * time.Second
	answerWithin = 30 * time.Second
	offlineAfter = pollFor + 15*time.Second
	maxWaiting   = 16
)

var (
	errOffline = errors.New("この機器は今つながっていません")
	errBusy    = errors.New("この機器への要求が多すぎます")
)

// request is what a machine is asked to do. The machine decides by itself whether it does it.
type request struct {
	ID     string `json:"id"`
	Op     string `json:"op"` // "conversations" | "history" | "image" | "rules" | "question" | "models" | "send" | "stop" | "answer" | "queue" | "unqueue"
	Client string `json:"client"`
	Conv   string `json:"conversation,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Since  string `json:"since,omitempty"` // the newest entry that the page has
	Turn   string `json:"turn,omitempty"`
	Item   string `json:"item,omitempty"`
	N      int    `json:"n,omitempty"` // which picture of the item
	Text   string `json:"text,omitempty"`
	Busy   bool   `json:"busy,omitempty"`  // the sender saw the app at work
	Model  string `json:"model,omitempty"` // for this message and what follows it, if not as it is
	Effort string `json:"effort,omitempty"`

	Answers []said   `json:"answers,omitempty"`
	Images  [][]byte `json:"images,omitempty"` // JPEG

	ctx   context.Context
	done  chan answer
	claim func() bool // for sends: whether it may leave now. They outlive the call that brought them.
}

type answer struct {
	OK      json.RawMessage `json:"ok,omitempty"`
	Problem *problem        `json:"problem,omitempty"`
	image   *picture
}

type picture struct {
	kind string
	body []byte
}

type problem struct {
	Kind string `json:"kind"` // "offline" | "unsupported" | "refused"
	Why  string `json:"why"`
}

var gone = answer{Problem: &problem{Kind: "offline", Why: errOffline.Error()}}

type line struct {
	queue []*request
	asked map[string]*request
	wake  chan struct{} // closed when there is something new
	seen  time.Time
	build string // what the machine says it runs, "" if it does not say
}

func (l *line) ring() {
	close(l.wake)
	l.wake = make(chan struct{})
}

// broker passes requests to machines that call in. It lives in RAM and keeps nothing.
type broker struct {
	mu    sync.Mutex
	lines map[string]*line
	now   func() time.Time
}

func newBroker(now func() time.Time) *broker {
	return &broker{lines: map[string]*line{}, now: now}
}

// runs notes what a machine that calls in says it runs.
func (b *broker) runs(name, build string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.line(name).build = build
}

// build is false for a machine that has not called since the start.
func (b *broker) build(name string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.lines[name]
	if l == nil {
		return "", false
	}
	return l.build, true
}

// line is called with the lock held.
func (b *broker) line(name string) *line {
	l := b.lines[name]
	if l == nil {
		l = &line{asked: map[string]*request{}, wake: make(chan struct{})}
		b.lines[name] = l
	}
	return l
}

func (b *broker) online(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.lines[name]
	return l != nil && b.now().Sub(l.seen) < offlineAfter
}

// ask waits for the answer of a machine.
func (b *broker) ask(ctx context.Context, name string, r request) (answer, error) {
	if !b.online(name) {
		return answer{}, errOffline
	}
	ctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()
	r.ID, r.ctx, r.done = rand.Text(), ctx, make(chan answer, 1)
	b.mu.Lock()
	l := b.lines[name]
	if len(l.queue)+len(l.asked) >= maxWaiting {
		b.mu.Unlock()
		return answer{}, errBusy
	}
	l.queue = append(l.queue, &r)
	l.ring()
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(l.asked, r.ID)
		b.mu.Unlock()
	}()
	select {
	case a := <-r.done:
		return a, nil
	case <-ctx.Done():
		return answer{}, errOffline
	}
}

// deliver queues a send and waits a while for its outcome, which is in the store afterwards.
func (b *broker) deliver(ctx context.Context, name string, r *request) {
	ctx, cancel := context.WithTimeout(ctx, sendWait)
	defer cancel()
	r.ctx, r.done = ctx, make(chan answer, 1)
	b.mu.Lock()
	l := b.lines[name]
	if l == nil || len(l.queue)+len(l.asked) >= maxWaiting {
		b.mu.Unlock()
		return // never queued, so it expires
	}
	l.queue = append(l.queue, r)
	l.ring()
	b.mu.Unlock()
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	b.mu.Lock()
	delete(l.asked, r.ID)
	b.mu.Unlock()
}

// next is called by a known machine. It returns nil when there is nothing to do for a while.
func (b *broker) next(ctx context.Context, name string) *request {
	ctx, cancel := context.WithTimeout(ctx, pollFor)
	defer cancel()
	for first := true; ; first = false {
		b.mu.Lock()
		l := b.lines[name]
		if l == nil && first {
			l = b.line(name)
		}
		if l == nil { // dropped while it waited
			b.mu.Unlock()
			return nil
		}
		if first {
			l.seen = b.now()
		}
		for len(l.queue) > 0 {
			r := l.queue[0]
			l.queue = l.queue[1:]
			waiting := r.ctx.Err() == nil
			if waiting {
				l.asked[r.ID] = r
			}
			// A question that nobody waits for is dropped. A send goes out, if it still may.
			if r.claim == nil && waiting || r.claim != nil && r.claim() {
				b.mu.Unlock()
				return r
			}
			delete(l.asked, r.ID)
		}
		wake := l.wake
		b.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil
		}
	}
}

// answered accepts one answer, only from the machine that was asked.
func (b *broker) answered(name, id string, a answer) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.lines[name]
	if l == nil || l.asked[id] == nil {
		return false
	}
	l.asked[id].done <- a
	delete(l.asked, id)
	return true
}

// drop forgets a machine that was removed, and ends its calls and what was asked of it.
func (b *broker) drop(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.lines[name]
	if l == nil {
		return
	}
	for _, r := range l.queue {
		r.done <- gone
	}
	for id, r := range l.asked {
		r.done <- gone
		delete(l.asked, id)
	}
	l.queue = nil
	l.ring()
	delete(b.lines, name)
}
