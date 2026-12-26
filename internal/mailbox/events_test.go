package mailbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

type delivery struct {
	header http.Header
	body   map[string]any
	raw    string
}

// receiver is a service that gets webhooks and start calls.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	got    []delivery
	status int
	mute   bool // does not answer challenges
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{status: http.StatusOK}
	r.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		d := delivery{header: req.Header.Clone(), raw: string(raw)}
		_ = json.Unmarshal(raw, &d.body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if d.body["type"] == "verification" && !r.mute {
			_ = json.NewEncoder(w).Encode(map[string]any{"challenge": d.body["challenge"]})
			return
		}
		r.got = append(r.got, d)
		if r.status == http.StatusFound {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(r.status)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) take() []delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.got
	r.got = nil
	return got
}

func (r *receiver) answer(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
}

func secret(c string) string {
	return "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat(c, 32)))
}

// newEventsFixture has muse on MCP Events, and trusts the test server although it is on this host.
func newEventsFixture(t *testing.T) (*fixture, *receiver, Caller) {
	f, r := newFixture(t), newReceiver(t)
	f.box.peers = []Peer{
		{Name: "muse", Delivery: DeliveryEvents, WakeEvery: 5 * time.Minute, WakePerDay: 3},
		{Name: "pi", Delivery: DeliveryPost, WakeEvery: 5 * time.Minute, WakePerDay: 3, WakeURL: r.URL + "/start", WakeKey: "start-key"},
	}
	client := r.Client()
	client.CheckRedirect = f.box.out.client.CheckRedirect
	f.box.out = outbound{client}
	keys, err := f.st.ListMailboxAgentKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.Agent == "muse" {
			return f, r, Caller{Agent: "muse", Principal: "key:" + k.KeyID}
		}
	}
	t.Fatal("no key")
	return nil, nil, Caller{}
}

func eventParams(t *testing.T, s string) EventParams {
	t.Helper()
	var p EventParams
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fixture) subscribe(c Caller, url, secret, extra string) (map[string]any, *EventError) {
	f.t.Helper()
	return f.box.Subscribe(context.Background(), c, eventParams(f.t,
		`{"name":"letter.received","delivery":{"mode":"webhook","url":"`+url+`","secret":"`+secret+`"}`+extra+`}`))
}

func (f *fixture) wake() {
	f.t.Helper()
	if err := f.box.WakeAgents(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) allow(agent, url string) {
	f.t.Helper()
	ctx := context.Background()
	if _, _, err := f.st.AskMailboxCallbackHost(ctx, agent, CallbackHost(url), f.box.now()); err != nil {
		f.t.Fatal(err)
	}
	if err := f.box.SetCallbackHost(ctx, agent, CallbackHost(url), true); err != nil {
		f.t.Fatal(err)
	}
}

func wantCode(t *testing.T, e *EventError, code int, reason any) {
	t.Helper()
	if e == nil || e.Code != code || (reason != nil && e.Data["reason"] != reason) {
		t.Fatalf("error = %+v, want %d %v", e, code, reason)
	}
}

func TestOnlyPublicAddresses(t *testing.T) {
	for _, a := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.100.100.100", "0.0.0.0", "224.0.0.1", "255.255.255.255",
		"198.18.0.1", "192.0.2.1", "::1", "::", "fe80::1", "fd7a:115c:a1e0::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:a00:1::", "2001:db8::1", "ff02::1",
	} {
		if isPublic(netip.MustParseAddr(a)) {
			t.Errorf("%s counts as public", a)
		}
	}
	for _, a := range []string{"8.8.8.8", "::ffff:8.8.8.8", "2606:4700::1111"} {
		if !isPublic(netip.MustParseAddr(a)) {
			t.Errorf("%s does not count as public", a)
		}
	}

	r := newReceiver(t)
	for _, url := range []string{r.URL, strings.Replace(r.URL, "127.0.0.1", "localhost", 1)} {
		if _, _, category := newOutbound().post(context.Background(), url, http.Header{}, nil); category != failRefused {
			t.Fatalf("%s: %q", url, category)
		}
	}
	if len(r.take()) != 0 {
		t.Fatal("this host was called")
	}
}

func TestSubscribe_NeedsTheHumanAndTheReceiver(t *testing.T) {
	f, r, muse := newEventsFixture(t)
	url := r.URL + "/hook?token=PRIVATE"

	_, e := f.subscribe(Caller{Agent: "pi", Principal: "key:x"}, url, secret("a"), "")
	wantCode(t, e, -32026, nil)
	for _, bad := range []string{"http://example.com/", "https://", "https://u:p@example.com/", "https://exämple.com/", "nonsense"} {
		_, e = f.subscribe(muse, bad, secret("a"), "")
		wantCode(t, e, -32602, nil)
	}
	for _, s := range []string{"", "whsec_c2hvcnQ=", strings.TrimPrefix(secret("a"), "whsec_")} {
		_, e = f.subscribe(muse, url, s, "")
		wantCode(t, e, -32602, nil)
	}
	if len(f.phone()) != 0 {
		t.Fatal("a wrong request reached the human")
	}

	for range 2 {
		_, e = f.subscribe(muse, url, secret("a"), "")
		wantCode(t, e, -32024, "callback_not_allowed")
	}
	// A client may show its model only that something failed, so the tools say it too.
	waits := func() bool {
		var both int
		for _, tool := range []string{"wait", "show"} {
			out, err := f.box.Call(context.Background(), "muse", tool, nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, "許可を待っています") {
				both++
			}
		}
		return both == 2
	}
	if !waits() {
		t.Fatal("the agent cannot learn why it was refused")
	}
	if items := f.phone(); len(items) != 1 || strings.Contains(items[0].Event.Text+items[0].Event.Body, "127.0.0.1") {
		t.Fatalf("%+v", items)
	}
	hosts, _ := f.box.CallbackHosts(context.Background())
	if len(hosts) != 1 || hosts[0].Allowed || "https://"+hosts[0].Host != r.URL {
		t.Fatalf("%+v", hosts)
	}
	if err := f.box.SetCallbackHost(context.Background(), "muse", hosts[0].Host, true); err != nil || len(f.phone()) != 0 {
		t.Fatal(err, "or the alert stayed")
	}
	if waits() {
		t.Fatal("still told to ask the user")
	}

	r.mute = true
	_, e = f.subscribe(muse, url, secret("a"), "")
	wantCode(t, e, -32027, failChallenge)
	r.answer(http.StatusFound)
	_, e = f.subscribe(muse, url, secret("a"), "")
	wantCode(t, e, -32027, fail4xx)
	if got := r.take(); len(got) != 2 { // the redirect was not followed
		t.Fatalf("%d calls", len(got))
	}
	r.mute = false
	r.answer(http.StatusOK)
	first, e := f.subscribe(muse, url, secret("a"), `,"ttlMs":1`)
	if e != nil {
		t.Fatal(e, e.Data)
	}
	if first["refreshBefore"] != isoTime(f.box.now().Add(minSubscriptionTTL)) || first["truncated"] != false || first["deliveryStatus"] != nil {
		t.Fatal(first)
	}
	r.mute = true // a second check is not needed
	again, e := f.subscribe(muse, url, secret("a"), `,"ttlMs":null,"cursor":"0"`)
	if e != nil || again["id"] != first["id"] || again["refreshBefore"] != isoTime(f.box.now().Add(maxSubscriptionTTL)) || again["deliveryStatus"] == nil {
		t.Fatal(again, e)
	}
	if other, _ := f.subscribe(muse, url+"2", secret("a"), ""); other != nil {
		t.Fatal("another address went unchecked")
	}
}

func TestSubscribe_ChecksAreBounded(t *testing.T) {
	f, r, muse := newEventsFixture(t)
	f.allow("muse", r.URL)
	r.mute = true
	for range maxChecksPerHour {
		_, e := f.subscribe(muse, r.URL, secret("a"), "")
		wantCode(t, e, -32027, nil)
	}
	_, e := f.subscribe(muse, r.URL, secret("a"), "")
	wantCode(t, e, -32025, nil)
	f.later(61 * time.Minute)
	_, e = f.subscribe(muse, r.URL, secret("a"), "")
	wantCode(t, e, -32027, nil)
}

func TestWebhook(t *testing.T) {
	f, r, muse := newEventsFixture(t)
	f.allow("muse", r.URL)
	sub, e := f.subscribe(muse, r.URL, secret("a"), "")
	if e != nil {
		t.Fatal(e)
	}
	send := func(subject string) string {
		t.Helper()
		return f.call("claude", "send", `{"to":"muse","subject":"`+subject+`","body":"PRIVATE"}`).ID
	}

	id := send("SECRET")
	f.wake()
	got := r.take()
	if len(got) != 1 {
		t.Fatalf("%d deliveries", len(got))
	}
	d := got[0]
	h := d.header
	if d.body["name"] != "letter.received" || d.body["eventId"] == nil || d.body["cursor"] != "1" || d.body["type"] != nil ||
		d.body["data"].(map[string]any)["letter_id"] != id || strings.Contains(d.raw, "PRIVATE") || strings.Contains(d.raw, "SECRET") ||
		h.Get("X-MCP-Subscription-Id") != sub["id"] || h.Get("Content-Type") != "application/json" {
		t.Fatalf("%v %s", h, d.raw)
	}
	if want := sign(secret("a"), h.Get("webhook-id"), h.Get("webhook-timestamp"), []byte(d.raw)); h.Get("webhook-signature") != want {
		t.Fatalf("signature %s, want %s", h.Get("webhook-signature"), want)
	}

	// The next one waits for the pace, and is left out if muse finds it first.
	send("2")
	f.wake()
	f.later(time.Minute)
	f.wake()
	if len(r.take()) != 0 {
		t.Fatal("the pace was not kept")
	}
	f.call("muse", "wait", `{}`)
	f.call("muse", "wait", `{}`)
	f.later(5 * time.Minute)
	f.wake()
	if got := r.take(); len(got) != 0 {
		t.Fatalf("told about a letter that was read: %s", got[0].raw)
	}

	// Failures: the same message again, signed anew, and at the end given up.
	r.answer(http.StatusInternalServerError)
	send("3")
	f.wake()
	if _, e := f.subscribe(muse, r.URL, secret("b"), ""); e != nil {
		t.Fatal(e)
	}
	for _, after := range retryAfter {
		f.later(after - time.Second)
		f.wake()
		f.later(time.Second)
		f.wake()
	}
	f.later(20 * time.Minute)
	f.wake()
	tries := r.take()
	if len(tries) != len(retryAfter)+1 {
		t.Fatalf("%d tries", len(tries))
	}
	for _, d := range tries {
		if d.header.Get("webhook-id") != tries[0].header.Get("webhook-id") || d.raw != tries[0].raw {
			t.Fatal("a retry must be the same message")
		}
	}
	if s := strings.Fields(tries[1].header.Get("webhook-signature")); len(s) != 2 ||
		s[0] != sign(secret("b"), tries[1].header.Get("webhook-id"), tries[1].header.Get("webhook-timestamp"), []byte(tries[1].raw)) {
		t.Fatalf("while the secret changes both sign: %v", s)
	}
	wakes, _ := f.box.Wakes(context.Background(), 10)
	if len(wakes) != 2 || wakes[0].Outcome != fail5xx || wakes[1].Outcome != wakeOK {
		t.Fatalf("%+v", wakes)
	}
	status, _ := f.subscribe(muse, r.URL, secret("b"), "")
	if st := status["deliveryStatus"].(map[string]any); st["lastError"] != fail5xx || st["failedSince"] == nil || st["lastDeliveryAt"] == nil {
		t.Fatal(status)
	}

	// The daily limit.
	r.answer(http.StatusOK)
	send("4")
	f.wake()
	if len(r.take()) != 1 {
		t.Fatal("the third of the day is allowed")
	}
	f.later(time.Hour)
	send("5")
	f.wake()
	if len(r.take()) != 0 {
		t.Fatal("over the daily limit")
	}

	// Stopping everything stops the calls; taking the key away ends the subscription.
	f.later(24*time.Hour - time.Minute)
	if _, e := f.subscribe(muse, r.URL, secret("b"), ""); e != nil {
		t.Fatal(e)
	}
	r.take()
	if err := f.box.SetStopped(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	f.wake()
	if len(r.take()) != 0 {
		t.Fatal("called while stopped")
	}
	if err := f.box.SetStopped(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if err := f.box.RevokeKey(context.Background(), strings.TrimPrefix(muse.Principal, "key:")); err != nil {
		t.Fatal(err)
	}
	f.wake()
	if got := r.take(); len(got) != 1 || got[0].body["type"] != "terminated" || !strings.HasPrefix(got[0].header.Get("webhook-id"), "msg_terminated_") {
		t.Fatalf("%v", got)
	}
	if subs, _ := f.box.Subscriptions(context.Background()); len(subs) != 0 {
		t.Fatal("the subscription is still there")
	}
}

func TestWebhook_EndsByEitherSide(t *testing.T) {
	f, r, muse := newEventsFixture(t)
	f.allow("muse", r.URL)
	if _, e := f.subscribe(muse, r.URL, secret("a"), ""); e != nil {
		t.Fatal(e)
	}
	r.answer(http.StatusGone)
	f.call("claude", "send", `{"to":"muse","subject":"s","body":"b"}`)
	f.wake()
	f.later(time.Hour)
	f.wake()
	if got := r.take(); len(got) != 1 {
		t.Fatalf("410 means no more tries, got %d", len(got))
	}
	unsubscribe := func() *EventError {
		return f.box.Unsubscribe(context.Background(), muse, eventParams(t, `{"name":"letter.received","delivery":{"url":"`+r.URL+`"}}`))
	}
	if e := unsubscribe(); e != nil {
		t.Fatal(e)
	}
	wantCode(t, unsubscribe(), -32023, nil)

	r.answer(http.StatusOK)
	if _, e := f.subscribe(muse, r.URL, secret("a"), `,"cursor":"0"`); e != nil {
		t.Fatal(e)
	}
	if err := f.box.SetCallbackHost(context.Background(), "muse", CallbackHost(r.URL), false); err != nil {
		t.Fatal(err)
	}
	f.wake()
	if subs, _ := f.box.Subscriptions(context.Background()); len(subs) != 0 || len(r.take()) != 0 {
		t.Fatal("a host that is no longer allowed was called, or kept")
	}
}

func TestPollEvents(t *testing.T) {
	f, _, _ := newEventsFixture(t)
	poll := func(s string) map[string]any {
		t.Helper()
		out, e := f.box.PollEvents(context.Background(), "muse", eventParams(t, s))
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	if a := poll(`{"name":"letter.received","cursor":null}`); a["cursor"] != "0" || len(a["events"].([]Occurrence)) != 0 {
		t.Fatal(a)
	}
	for _, s := range []string{"1", "2", "3"} {
		f.call("claude", "send", `{"to":"muse","subject":"`+s+`","body":"b"}`)
		f.later(time.Minute)
	}
	a := poll(`{"name":"letter.received","cursor":"0","arguments":{},"maxEvents":2}`)
	if len(a["events"].([]Occurrence)) != 2 || a["cursor"] != "2" || a["hasMore"] != true || a["truncated"] != false {
		t.Fatal(a)
	}
	if a = poll(`{"name":"letter.received","cursor":"2"}`); len(a["events"].([]Occurrence)) != 1 || a["cursor"] != "3" || a["hasMore"] != false {
		t.Fatal(a)
	}
	if a = poll(`{"name":"letter.received","cursor":"0","maxAgeMs":90000}`); len(a["events"].([]Occurrence)) != 1 || a["truncated"] != true {
		t.Fatal(a)
	}
	if a = poll(`{"name":"letter.replied","cursor":"0"}`); len(a["events"].([]Occurrence)) != 0 || a["cursor"] != "3" {
		t.Fatal(a)
	}
	if a = poll(`{"name":"letter.received","cursor":"99"}`); a["truncated"] != true || len(a["events"].([]Occurrence)) != 3 {
		t.Fatal(a)
	}
	for s, code := range map[string]int{
		`{"name":"x"}`: -32023, `{"name":"letter.received","cursor":"x"}`: -32602, `{"name":"letter.received","arguments":{"a":1}}`: -32602,
	} {
		_, e := f.box.PollEvents(context.Background(), "muse", eventParams(t, s))
		wantCode(t, e, code, nil)
	}
}

func TestStartURL(t *testing.T) {
	f, r, _ := newEventsFixture(t)
	f.call("claude", "send", `{"to":"pi","subject":"first","body":"PRIVATE"}`)
	last := f.call("claude", "send", `{"to":"pi","subject":"SECRET","body":"PRIVATE"}`).ID
	f.wake()
	got := r.take()
	if len(got) != 1 || got[0].header.Get("Authorization") != "Bearer start-key" || got[0].raw != `{"letter_id":"`+last+`","type":"letter.received"}` {
		t.Fatalf("one call for both letters, got %+v", got)
	}
	f.later(time.Hour)
	f.wake()
	if len(r.take()) != 0 {
		t.Fatal("called twice for the same letters")
	}

	r.answer(http.StatusBadGateway)
	f.call("claude", "send", `{"to":"pi","subject":"s","body":"b"}`)
	f.wake()
	f.later(time.Hour)
	f.wake()
	if len(r.take()) != 1 {
		t.Fatal("a failed start must not be repeated")
	}
	wakes, _ := f.box.Wakes(context.Background(), 10)
	if !slices.ContainsFunc(wakes, func(w store.MailboxWake) bool { return w.Agent == "pi" && w.Outcome == fail5xx }) {
		t.Fatalf("%+v", wakes)
	}

	// An agent that is already asking needs no start.
	r.answer(http.StatusOK)
	f.box.enterWait("pi")
	f.call("claude", "send", `{"to":"pi","subject":"later","body":"b"}`)
	f.wake()
	if len(r.take()) != 0 {
		t.Fatal("called while it was asking")
	}
	f.box.leaveWait("pi")
	f.wake()
	if len(r.take()) != 1 {
		t.Fatal("not called")
	}
}

func TestStream_EndsWithTheAccess(t *testing.T) {
	f, _, muse := newEventsFixture(t)
	f.box.heartbeat = 10 * time.Millisecond
	var got []string
	e := f.box.StreamEvents(context.Background(), muse, eventParams(t, `{"name":"letter.received"}`), func(method string, params map[string]any) error {
		if method == "heartbeat" && got[len(got)-1] == "active" {
			if err := f.box.RevokeKey(context.Background(), strings.TrimPrefix(muse.Principal, "key:")); err != nil {
				t.Error(err)
			}
		}
		got = append(got, method)
		return nil
	})
	if e != nil || !slices.Equal(got, []string{"active", "heartbeat", "terminated"}) {
		t.Fatal(got, e)
	}
	if f.box.waiting["muse"] != 0 {
		t.Fatal("the stream still counts")
	}
}
