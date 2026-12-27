package mailbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
)

// ringer is the phone behind the real ntfy delivery.
type ringer struct {
	f    *fixture
	d    *attention.Deliverer
	mu   sync.Mutex
	sent []string // every message that rang
}

func newRinger(f *fixture) *ringer {
	r := &ringer{f: f}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if req.Method == http.MethodPost { // the other one takes a message away
			r.sent = append(r.sent, string(body))
		}
	}))
	f.t.Cleanup(srv.Close)
	r.d = attention.NewDeliverer(attention.NtfyConfig{
		Store: f.st, URL: srv.URL, UrgentTopic: "urgent", NormalTopic: "normal", IssuerURL: "https://gw.example",
		PushAfter: time.Minute, Clock: func() time.Time { return time.Unix(f.now.Load(), 0) },
	})
	return r
}

// rang delivers what is due and returns how often the phone has rung so far.
func (r *ringer) rang() int {
	r.f.t.Helper()
	if err := r.d.Tick(context.Background()); err != nil {
		r.f.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

// fill lets an agent write until its 24 hours are used up. It takes three hours.
func (f *fixture) fill(from, to string) {
	f.t.Helper()
	for i := range 100 {
		if i > 0 && i%30 == 0 {
			f.refused(from, "send", `{"to":"`+to+`","kind":"notice","subject":"SUBJECT","body":"BODY"}`, "1 時間に送れる上限")
			f.later(time.Hour)
		}
		f.call(from, "send", fmt.Sprintf(`{"to":%q,"kind":"notice","subject":"SUBJECT %d","body":"BODY"}`, to, i))
	}
}

const oneMore = `{"to":"pi","kind":"notice","subject":"SUBJECT","body":"BODY"}`

func TestDayLimitRingsOnce(t *testing.T) {
	f := newFixture(t)
	r := newRinger(f)
	asked := f.call("pi", "send", `{"to":"muse","subject":"SUBJECT","body":"BODY"}`)
	f.call("muse", "wait", `{}`)
	f.fill("muse", "pi")
	f.later(2 * time.Minute)
	if n := r.rang(); n != 0 {
		t.Fatalf("neither the hourly limit nor the last letter that still went out rings, got %d", n)
	}

	// Refused again and again for a day, in every way to write.
	hit := f.now.Load()
	for f.now.Load() < hit+int64((20*time.Hour).Seconds()) {
		f.refused("muse", "send", oneMore, "24 時間に送れる上限の 100 通")
		f.refused("muse", "reply", `{"id":"`+asked.ID+`","body":"BODY"}`, "利用者に知らせた")
		f.refused("muse", "reply", `{"id":"`+asked.ID+`","outcome":"working","body":"BODY"}`, "上限")
		f.later(10 * time.Minute)
		if n := r.rang(); n != 1 {
			t.Fatalf("rang %d times, want 1", n)
		}
	}
	var msg struct {
		Topic, Title, Message string
		Priority              int
	}
	if err := json.Unmarshal([]byte(r.sent[0]), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Topic != "urgent" || msg.Priority != 4 || msg.Title != "muse の送信: 失敗" || !strings.HasPrefix(msg.Message, "muse が、24 時間に送れる上限の 100 通") {
		t.Fatalf("%+v", msg)
	}
	if s := r.sent[0]; strings.Contains(s, "SUBJECT") || strings.Contains(s, "BODY") {
		t.Fatalf("a lock screen must not show what a letter says: %s", s)
	}

	// The human puts the entry away, and the gateway restarts.
	items := f.phone()
	if len(items) != 1 {
		t.Fatalf("%+v", items)
	}
	if _, err := f.st.ResolveAttentionItem(context.Background(), items[0].ItemID, time.Unix(f.now.Load(), 0)); err != nil {
		t.Fatal(err)
	}
	f.box = New(Config{Store: f.st, Peers: []Peer{{Name: "muse"}, {Name: "pi"}}, TTL: 24 * time.Hour, Limits: f.box.limits, Clock: f.box.now})
	f.refused("muse", "send", oneMore, "24 時間")
	f.later(2 * time.Minute)
	if n := r.rang(); n != 1 {
		t.Fatalf("rang %d times, want 1", n)
	}
}

func TestDayLimitRingsPerAgentAndDay(t *testing.T) {
	f := newFixture(t)
	r := newRinger(f)
	try := func(agent string, want int) {
		t.Helper()
		var wg sync.WaitGroup
		for range 8 { // at the same moment
			wg.Go(func() {
				_, _ = f.box.Call(context.Background(), agent, "send", json.RawMessage(strings.Replace(oneMore, `"pi"`, `"claude"`, 1)))
			})
		}
		wg.Wait()
		f.later(2 * time.Minute)
		if n := r.rang(); n != want {
			t.Fatalf("%s: rang %d times, want %d", agent, n, want)
		}
	}
	f.fill("muse", "pi")
	try("muse", 1)
	f.fill("pi", "muse")
	try("pi", 2)
	try("muse", 2)

	// A day later the letters are free again, and a new flood is news again.
	f.later(25 * time.Hour)
	f.fill("muse", "pi")
	if n := r.rang(); n != 2 {
		t.Fatalf("rang %d times, want 2", n)
	}
	try("muse", 3)
	try("muse", 3)
}
