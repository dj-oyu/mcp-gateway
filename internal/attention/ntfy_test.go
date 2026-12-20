package attention

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	urgentTopic = "urgent-SECRETTOPIC"
	normalTopic = "normal-SECRETTOPIC"
	ntfyToken   = "tk_SECRETTOKEN"
)

type published struct {
	Topic, Title, Message, Click string
	Priority                     int
	SequenceID                   string `json:"sequence_id"`
}

// fakeNtfy behaves like ntfy.sh plus the phone that is subscribed to it.
type fakeNtfy struct {
	t      *testing.T
	mu     sync.Mutex
	srv    *httptest.Server
	log    []string // "push <priority> <text>" | "clear <topic>"
	bodies []published
	raw    []string
	phone  map[string]bool // sequence id -> shown
	// respond overrides the answer; reached tells whether the phone got it anyway.
	respond func(r *http.Request) (status int, header http.Header, reached bool)
}

func newFakeNtfy(t *testing.T) *fakeNtfy {
	n := &fakeNtfy{t: t, phone: map[string]bool{}}
	n.srv = httptest.NewServer(n)
	t.Cleanup(n.srv.Close)
	return n
}

func (n *fakeNtfy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer "+ntfyToken {
		n.t.Errorf("authorization = %q", got)
	}
	status, reached := http.StatusOK, true
	if n.respond != nil {
		var h http.Header
		status, h, reached = n.respond(r)
		for k, v := range h {
			w.Header()[k] = v
		}
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/":
		var p published
		if err := json.Unmarshal(body, &p); err != nil {
			n.t.Errorf("publish body: %v", err)
		}
		n.raw, n.bodies = append(n.raw, string(body)), append(n.bodies, p)
		n.log = append(n.log, fmt.Sprintf("push %d %s", p.Priority, p.Message))
		if reached {
			n.phone[p.SequenceID] = true
		}
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/clear"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 3 {
			n.t.Errorf("clear path = %s", r.URL.Path)
		}
		n.log = append(n.log, "clear "+parts[0])
		if reached {
			delete(n.phone, parts[1])
		}
	default:
		n.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	w.WriteHeader(status)
}

func (n *fakeNtfy) take() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.log
	n.log = nil
	return out
}

func (n *fakeNtfy) answer(status int, header http.Header, reached bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.respond = func(*http.Request) (int, http.Header, bool) { return status, header, reached }
}

type deliveryFixture struct {
	*fixture
	ntfy *fakeNtfy
	d    *Deliverer
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	f := &deliveryFixture{fixture: newFixture(t, internalToken), ntfy: newFakeNtfy(t)}
	f.restart()
	return f
}

// restart drops everything the worker keeps in RAM.
func (f *deliveryFixture) restart() {
	f.d = NewDeliverer(NtfyConfig{
		Store: f.st, URL: f.ntfy.srv.URL, UrgentTopic: urgentTopic, NormalTopic: normalTopic, Token: ntfyToken,
		IssuerURL: "https://gw.example", PushAfter: time.Minute, Clock: func() time.Time { return f.now },
	})
}

func (f *deliveryFixture) tick(after time.Duration) []string {
	f.t.Helper()
	f.now = f.now.Add(after)
	if err := f.d.Tick(context.Background()); err != nil {
		f.t.Fatalf("tick: %v", err)
	}
	return f.ntfy.take()
}

func (f *deliveryFixture) expect(after time.Duration, want ...string) {
	f.t.Helper()
	if got := f.tick(after); strings.Join(got, "|") != strings.Join(want, "|") {
		f.t.Fatalf("requests = %q, want %q", got, want)
	}
}

// from sends an event for a separate source, so that items do not supersede each other.
func (f *deliveryFixture) from(session, kind, text string) {
	f.t.Helper()
	body := fmt.Sprintf(`{"kind":%q,"text":%q,"body":"BODY","source":{"node":"pc","client":"codex","session":%q}}`, kind, text, session)
	if r := f.node(body); r.code != http.StatusAccepted {
		f.t.Fatalf("send: %+v", r)
	}
}

func (f *deliveryFixture) delivery(step string) store.AttentionDelivery {
	f.t.Helper()
	var found []store.AttentionDelivery
	for _, id := range f.allItemIDs() {
		list, err := f.st.ListAttentionDeliveries(context.Background(), id)
		if err != nil {
			f.t.Fatal(err)
		}
		for _, d := range list {
			if d.Step == step {
				found = append(found, d)
			}
		}
	}
	if len(found) != 1 {
		f.t.Fatalf("%s deliveries = %d, want 1", step, len(found))
	}
	return found[0]
}

func (f *deliveryFixture) allItemIDs() []string {
	var ids []string
	for _, it := range f.open() {
		ids = append(ids, it.ItemID)
	}
	f.ntfy.mu.Lock()
	defer f.ntfy.mu.Unlock()
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	for _, b := range f.ntfy.bodies {
		if !seen[b.SequenceID] {
			seen[b.SequenceID] = true
			ids = append(ids, b.SequenceID)
		}
	}
	return ids
}

func TestNtfy_AnsweredInTimeNeverRings(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.expect(59 * time.Second)
	f.device(`{"kind":"running"}`)
	f.expect(time.Hour)
}

func TestNtfy_MessageContent(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"印刷物を取り出して","body":"BODY","ref":"REF"}`)
	f.from("s", "done", "できた")
	f.expect(time.Minute, "push 4 印刷物を取り出して", "push 2 できた")
	b := f.ntfy.bodies
	id := f.open()[0].ItemID
	want := published{Topic: urgentTopic, Title: "printer: 確認待ち", Message: "印刷物を取り出して",
		Click: "https://gw.example/ui/attention?item=" + id, Priority: 4, SequenceID: id}
	if b[0] != want {
		t.Fatalf("got  %+v\nwant %+v", b[0], want)
	}
	// Without a label the title still says where to go.
	if b[1].Topic != normalTopic || b[1].Title != "pc/codex: 完了" {
		t.Fatalf("got %+v", b[1])
	}
	for _, raw := range f.ntfy.raw {
		if strings.Contains(raw, "BODY") || strings.Contains(raw, "REF") {
			t.Fatalf("body or ref left the gateway: %s", raw)
		}
	}
}

func TestNtfy_ResolveClearsThePhone(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.expect(time.Minute, "push 4 a")
	f.expect(5 * time.Second)
	if _, err := f.st.ResolveAttentionItem(context.Background(), f.open()[0].ItemID, f.now); err != nil {
		t.Fatal(err)
	}
	f.expect(time.Second, "clear "+urgentTopic)
	f.expect(time.Hour)
	if len(f.ntfy.phone) != 0 {
		t.Fatal("the phone still shows it")
	}
}

func TestNtfy_RemindsBlockedOnce(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.from("s", "failed", "b")
	f.expect(time.Minute, "push 4 a", "push 4 b")
	f.expect(30*time.Minute - time.Second)
	f.expect(time.Second, "push 5 a")
	f.expect(5 * time.Hour)
}

func TestNtfy_SupersedingItemRingsAndOldOneIsCleared(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.expect(time.Minute, "push 4 a")
	f.device(`{"kind":"blocked","text":"b"}`)
	f.expect(time.Second, "push 4 b", "clear "+urgentTopic)
	if len(f.ntfy.phone) != 1 || !f.ntfy.phone[f.open()[0].ItemID] {
		t.Fatalf("phone = %v", f.ntfy.phone)
	}
}

func TestNtfy_UrgentKeepsTryingThroughAnOutage(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.from("s", "done", "b")
	f.ntfy.answer(http.StatusBadGateway, nil, false)
	urgent, normal := 0, 0
	f.now = f.now.Add(time.Minute)
	for i := 0; i < 6*60; i++ { // six hours
		for _, r := range f.tick(time.Minute) {
			if r == "push 4 a" {
				urgent++
			} else {
				normal++
			}
		}
	}
	if normal != 5 {
		t.Fatalf("done was tried %d times, want 5", normal)
	}
	if urgent < 24 || urgent > 32 {
		t.Fatalf("blocked was tried %d times in six hours, want one per 15 minutes", urgent)
	}
	f.ntfy.answer(http.StatusOK, nil, true)
	f.expect(15*time.Minute, "push 4 a")
	// The reminder counts from the push that arrived, not from the first try.
	f.expect(29 * time.Minute)
	f.expect(time.Minute, "push 5 a")
}

func TestNtfy_BackoffGrows(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"done","text":"a"}`)
	f.ntfy.answer(http.StatusInternalServerError, nil, false)
	f.expect(time.Minute, "push 2 a")
	for _, wait := range []time.Duration{10, 30, 90, 270} {
		f.expect(wait*time.Second - time.Second)
		f.expect(time.Second, "push 2 a")
	}
	f.expect(24 * time.Hour)
	if d := f.delivery("push"); d.State != "failed" || d.Attempts != 5 || !strings.Contains(d.LastError, "500") {
		t.Fatalf("delivery = %+v", d)
	}
	if len(f.open()) != 1 {
		t.Fatal("a failed delivery must not close the item")
	}
}

func TestNtfy_PermanentErrorIsNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusFound} {
		f := newDeliveryFixture(t)
		f.device(`{"kind":"failed","text":"a"}`)
		f.ntfy.answer(status, http.Header{"Location": {"/elsewhere"}}, false)
		f.expect(time.Minute, "push 4 a")
		f.expect(time.Hour)
		if d := f.delivery("push"); d.State != "failed" {
			t.Fatalf("%d: delivery = %+v", status, d)
		}
	}
}

func TestNtfy_RateLimitPausesEverything(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.now = f.now.Add(time.Second)
	f.from("s", "blocked", "b")
	f.ntfy.answer(http.StatusTooManyRequests, http.Header{"Retry-After": {"600"}}, false)
	f.expect(time.Minute, "push 4 a")
	f.ntfy.answer(http.StatusOK, nil, true)
	f.expect(599 * time.Second)
	got := f.tick(time.Second)
	if len(got) != 2 {
		t.Fatalf("after the pause: %q", got)
	}
}

func TestNtfy_DailyBudget(t *testing.T) {
	f := newDeliveryFixture(t)
	for i := 0; i < 160; i++ {
		f.from(fmt.Sprintf("d%d", i), "done", "d")
	}
	if n := len(f.tick(time.Minute)); n != 150 {
		t.Fatalf("done pushes = %d, want 150", n)
	}
	for i := 0; i < 60; i++ {
		f.from(fmt.Sprintf("b%d", i), "failed", "b")
	}
	if n := len(f.tick(time.Minute)); n != 50 {
		t.Fatalf("urgent pushes = %d, want 50", n)
	}
	if len(f.open()) != 220 {
		t.Fatalf("open = %d, want 220", len(f.open()))
	}
	// Urgent ones are postponed, not dropped.
	total := 0
	for i := 0; i < 25; i++ {
		total += len(f.tick(time.Hour))
	}
	if total != 10 {
		t.Fatalf("postponed urgent pushes = %d, want 10", total)
	}
}

func TestNtfy_CrashAfterSendingStillClears(t *testing.T) {
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.now = f.now.Add(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	// The phone gets it, but the gateway stops before it learns the answer.
	f.ntfy.mu.Lock()
	f.ntfy.respond = func(*http.Request) (int, http.Header, bool) { cancel(); return 200, nil, true }
	f.ntfy.mu.Unlock()
	_ = f.d.Tick(ctx)
	f.ntfy.answer(http.StatusOK, nil, true)
	f.ntfy.take()
	f.restart()
	f.device(`{"kind":"running"}`)
	f.expect(time.Second, "clear "+urgentTopic)
	if len(f.ntfy.phone) != 0 {
		t.Fatal("the phone still shows it")
	}
}

func TestNtfy_SecretsStayOutOfErrorsAndLogs(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(io.Discard)
	f := newDeliveryFixture(t)
	f.device(`{"kind":"blocked","text":"a"}`)
	f.expect(time.Minute, "push 4 a")
	f.device(`{"kind":"running"}`)
	f.ntfy.srv.Close() // connection refused: Go puts the URL, and so the topic, into this error
	f.tick(time.Second)
	d := f.delivery("clear")
	if d.LastError == "" || d.Attempts != 1 {
		t.Fatalf("delivery = %+v", d)
	}
	if buf.Len() == 0 {
		t.Fatal("a delivery problem must be logged")
	}
	if s := d.LastError + buf.String(); strings.Contains(s, "SECRET") {
		t.Fatalf("secret leaked: %s", s)
	}
}

// Random traffic, failures, crashes and answers, checked against spec/quint/attention.qnt.
func TestNtfy_RandomRunsKeepInvariants(t *testing.T) {
	log.SetOutput(io.Discard)
	reached := map[string]int{}
	for seed := int64(0); seed < 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		f := newDeliveryFixture(t)
		open := map[string]bool{}
		refresh := func() {
			clear(open)
			for _, it := range f.open() {
				open[it.ItemID] = true
			}
		}
		var cancel context.CancelFunc
		f.ntfy.respond = func(r *http.Request) (int, http.Header, bool) {
			if r.Method == http.MethodPost {
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(b))
				var p published
				_ = json.Unmarshal(b, &p)
				if !open[p.SequenceID] {
					t.Errorf("seed %d: resolvedItemNeverPushed violated", seed)
				}
			}
			switch rng.Intn(8) {
			case 0:
				return 500, nil, rng.Intn(2) == 0
			case 1:
				return 429, http.Header{"Retry-After": {"30"}}, false
			case 2:
				reached["crash"]++
				cancel()
				return 200, nil, true
			}
			return 200, nil, true
		}
		run := func() {
			refresh()
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			_ = f.d.Tick(ctx)
			if ctx.Err() != nil {
				f.restart()
			}
			cancel()
		}
		kinds := []string{"running", "blocked", "failed", "done", "closed", "info"}
		for step := 0; step < 80; step++ {
			switch rng.Intn(4) {
			case 0:
				f.from(fmt.Sprint(rng.Intn(3)), kinds[rng.Intn(len(kinds))], "x")
			case 1:
				for id := range open {
					if _, err := f.st.ResolveAttentionItem(context.Background(), id, f.now); err != nil {
						t.Fatal(err)
					}
					break
				}
			default:
				f.now = f.now.Add(time.Duration(rng.Intn(400)) * time.Second)
				run()
			}
		}
		// Once the network is fine, the phone ends up showing exactly what is still open.
		f.ntfy.mu.Lock()
		f.ntfy.respond = nil
		f.ntfy.mu.Unlock()
		for i := 0; i < 40; i++ {
			f.now = f.now.Add(10 * time.Minute)
			run()
		}
		refresh()
		for id := range open {
			if !f.ntfy.phone[id] {
				list, _ := f.st.ListAttentionDeliveries(context.Background(), id)
				if len(list) == 0 || list[0].State != "failed" {
					t.Fatalf("seed %d: open item never reached the phone: %+v", seed, list)
				}
			}
		}
		for id := range f.ntfy.phone {
			if open[id] {
				reached["shown"]++
				continue
			}
			list, _ := f.st.ListAttentionDeliveries(context.Background(), id)
			cleared := false
			for _, d := range list {
				cleared = cleared || d.Step == "clear" && d.State == "failed"
			}
			if !cleared {
				t.Fatalf("seed %d: resolved item stays on the phone: %+v", seed, list)
			}
		}
		reached["requests"] += len(f.ntfy.bodies)
	}
	if reached["crash"] == 0 || reached["shown"] == 0 || reached["requests"] < 200 {
		t.Fatalf("random runs were too shallow: %v", reached)
	}
}
