package attention

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	internalToken = "internal-secret"
	goodID        = "4f0c2b7a9d3e41c88a61f0d2b5e7c913"
)

type fixture struct {
	t    *testing.T
	st   *store.Store
	svc  *Service
	mux  *http.ServeMux // public
	imux *http.ServeMux // internal
	now  time.Time
	dev  string // device token
}

func newFixture(t *testing.T, token string) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{t: t, st: st, mux: http.NewServeMux(), imux: http.NewServeMux(), now: time.Unix(1_800_000_000, 0)}
	f.svc = New(Config{Store: st, InternalToken: token, StaleAfter: 2 * time.Hour, Clock: func() time.Time { return f.now }})
	f.svc.RegisterPublicRoutes(f.mux)
	f.svc.RegisterInternalRoutes(f.imux)
	if f.dev, err = f.svc.IssueDeviceToken(context.Background(), "printer"); err != nil {
		t.Fatal(err)
	}
	return f
}

type reply struct {
	code   int
	header http.Header
	Receipt
	Error string `json:"error"`
}

func (f *fixture) send(mux *http.ServeMux, path, token, body string) reply {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	r := reply{code: rec.Code, header: rec.Header()}
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		f.t.Fatalf("response is not JSON (%d): %q", rec.Code, rec.Body.String())
	}
	return r
}
func (f *fixture) device(body string) reply {
	f.t.Helper()
	return f.send(f.mux, "/notify", f.dev, body)
}
func (f *fixture) node(body string) reply {
	f.t.Helper()
	return f.send(f.imux, "/internal/attention/events", internalToken, body)
}
func (f *fixture) open() []store.AttentionItem {
	f.t.Helper()
	items, err := f.st.ListOpenAttentionItems(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return items
}
func (f *fixture) onlyOpen() store.AttentionItem {
	f.t.Helper()
	items := f.open()
	if len(items) != 1 {
		f.t.Fatalf("open items = %d, want 1", len(items))
	}
	it, err := f.st.GetAttentionItem(context.Background(), items[0].ItemID)
	if err != nil {
		f.t.Fatal(err)
	}
	return it
}
func codes(ws []Warning) string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Code+":"+w.Field)
	}
	return strings.Join(out, ",")
}

func TestDevice_SmallestMessageOpensAndCloses(t *testing.T) {
	f := newFixture(t, internalToken)
	r := f.device(`{"kind":"blocked","needs":"hands","text":"印刷物を取り出して"}`)
	if r.code != http.StatusAccepted || r.Result != "accepted" || len(r.ID) != 32 || len(r.Warnings) != 0 {
		t.Fatalf("unexpected reply: %+v", r)
	}
	ev := f.onlyOpen().Event
	if ev.Principal != "device:printer" || ev.SourceID != "device/printer/main" || ev.Label != "printer" ||
		ev.Needs != "hands" || ev.Text != "印刷物を取り出して" || !ev.OccurredAt.Equal(f.now) {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if r := f.device(`{"kind":"running"}`); r.code != http.StatusAccepted || r.Result != "accepted" {
		t.Fatalf("running: %+v", r)
	}
	if n := len(f.open()); n != 0 {
		t.Fatalf("still open: %d", n)
	}
}

func TestDevice_Authentication(t *testing.T) {
	f := newFixture(t, internalToken)
	body := `{"kind":"blocked","text":"x"}`
	for name, tok := range map[string]string{"none": "", "garbage": "x", "wrong": strings.Repeat("A", len(f.dev)), "internal": internalToken} {
		if r := f.send(f.mux, "/notify", tok, body); r.code != http.StatusUnauthorized {
			t.Fatalf("%s: code = %d", name, r.code)
		}
	}
	if len(f.open()) != 0 || len(f.svc.Rejections()) != 0 {
		t.Fatal("unauthenticated traffic must leave no trace")
	}
	// A flood of bad requests must not lock a real device out.
	for i := 0; i < 500; i++ {
		f.send(f.mux, "/notify", "bad", body)
	}
	if r := f.device(body); r.code != http.StatusAccepted {
		t.Fatalf("device locked out: %d", r.code)
	}
	list, _ := f.st.ListAttentionTokens(context.Background())
	if err := f.st.RevokeAttentionToken(context.Background(), list[0].TokenID); err != nil {
		t.Fatal(err)
	}
	if r := f.device(body); r.code != http.StatusUnauthorized {
		t.Fatalf("revoked token: code = %d", r.code)
	}
}

func TestDevice_CannotSpeakForAnotherSource(t *testing.T) {
	f := newFixture(t, internalToken)
	r := f.device(`{"kind":"blocked","text":"x","source":{"node":"win11","client":"codex","session":"a"}}`)
	if r.code != http.StatusAccepted || codes(r.Warnings) != "field_ignored:source" {
		t.Fatalf("unexpected reply: %+v", r)
	}
	if src := f.onlyOpen().Event.SourceID; src != "device/printer/main" {
		t.Fatalf("source = %s", src)
	}
}

func TestIssueDeviceToken(t *testing.T) {
	f := newFixture(t, internalToken)
	for _, bad := range []string{"", "Printer", "a/b", "プリンター", strings.Repeat("a", 33)} {
		if _, err := f.svc.IssueDeviceToken(context.Background(), bad); err == nil {
			t.Fatalf("name %q must be refused", bad)
		}
	}
	if _, err := f.svc.IssueDeviceToken(context.Background(), "printer"); err == nil {
		t.Fatal("an active name must not be issued twice")
	}
}

func TestNode_FullMessage(t *testing.T) {
	f := newFixture(t, internalToken)
	r := f.node(fmt.Sprintf(`{"id":%q,"source":{"node":"win11-dev","client":"codex","session":"0199-é","label":"m5stack-2"},
		"kind":"blocked","needs":"decide","text":"許可待ち","body":"# detail","content_type":"text/markdown; charset=utf-8",
		"ref":"r@b","expected_at":%d,"occurred_at":%d}`, goodID, f.now.Unix()+60, f.now.Unix()-5))
	if r.code != http.StatusAccepted || r.ID != goodID || r.Result != "accepted" || len(r.Warnings) != 0 {
		t.Fatalf("unexpected reply: %+v", r)
	}
	got := f.onlyOpen().Event
	want := store.AttentionEvent{Principal: "node", EventID: goodID, SourceID: "win11-dev/codex/0199-é", Label: "m5stack-2",
		Kind: "blocked", Needs: "decide", Text: "許可待ち", Body: "# detail", ContentType: "text/markdown", Ref: "r@b",
		WarningsJSON: "[]", ExpectedAt: time.Unix(f.now.Unix()+60, 0), OccurredAt: time.Unix(f.now.Unix()-5, 0), ReceivedAt: f.now}
	if got != want {
		t.Fatalf("event:\n got %+v\nwant %+v", got, want)
	}
}

func TestNode_Authentication(t *testing.T) {
	body := `{"source":{"node":"n","client":"c","session":"s"},"kind":"blocked","text":"x"}`
	f := newFixture(t, internalToken)
	for _, tok := range []string{"", "wrong", f.dev} {
		if r := f.send(f.imux, "/internal/attention/events", tok, body); r.code != http.StatusUnauthorized {
			t.Fatalf("token %q: code = %d", tok, r.code)
		}
	}
	// Unlike the older internal APIs, an unset token closes the door instead of opening it.
	f = newFixture(t, "")
	for _, tok := range []string{"", "anything"} {
		if r := f.send(f.imux, "/internal/attention/events", tok, body); r.code != http.StatusForbidden {
			t.Fatalf("unset token, sent %q: code = %d", tok, r.code)
		}
	}
	if len(f.open()) != 0 {
		t.Fatal("unauthenticated event was stored")
	}
}

func TestNode_SourceIsRequiredAndReservedNamesAreRefused(t *testing.T) {
	f := newFixture(t, internalToken)
	for name, src := range map[string]string{
		"missing": `null`, "string": `"win11"`, "no session": `{"node":"n","client":"c"}`,
		"upper case": `{"node":"Win11","client":"c","session":"s"}`, "slash": `{"node":"a/b","client":"c","session":"s"}`,
		"control char": `{"node":"n","client":"c","session":"a\nb"}`, "long session": `{"node":"n","client":"c","session":"` + strings.Repeat("s", 129) + `"}`,
		"reserved mcp": `{"node":"mcp","client":"c","session":"s"}`, "reserved device": `{"node":"device","client":"printer","session":"main"}`,
	} {
		r := f.node(`{"kind":"blocked","text":"x","source":` + src + `}`)
		if r.code != http.StatusBadRequest || r.Result != "rejected" || !strings.Contains(r.Error, "source") {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	if len(f.open()) != 0 {
		t.Fatal("rejected event was stored")
	}
}

func TestWarnings(t *testing.T) {
	long := strings.Repeat("長", 281)
	now := int64(1_800_000_000)
	for name, c := range map[string]struct {
		fields string
		want   string
		check  func(store.AttentionEvent) bool
	}{
		"text missing":         {`"kind":"blocked"`, "text_missing:text", func(e store.AttentionEvent) bool { return e.Text == "内容の記載なし" }},
		"text blank":           {`"kind":"failed","text":"  \n"`, "text_missing:text", nil},
		"text wrong type":      {`"kind":"done","text":12`, "text_missing:text", nil},
		"text long":            {`"kind":"done","text":"` + long + `"`, "text_truncated:text", func(e store.AttentionEvent) bool { return len([]rune(e.Text)) == 280 && e.Body == long }},
		"text long with body":  {`"kind":"done","body":"b","text":"` + long + `"`, "text_truncated:text", func(e store.AttentionEvent) bool { return e.Body == "b" }},
		"text exactly 280":     {`"kind":"done","text":"` + long[3:] + `"`, "", nil},
		"needs omitted":        {`"kind":"failed","text":"x"`, "", func(e store.AttentionEvent) bool { return e.Needs == "review" }},
		"needs omitted 2":      {`"kind":"blocked","text":"x"`, "", func(e store.AttentionEvent) bool { return e.Needs == "decide" }},
		"needs unknown":        {`"kind":"blocked","text":"x","needs":"asap"`, "needs_defaulted:needs", func(e store.AttentionEvent) bool { return e.Needs == "decide" }},
		"content type unknown": {`"kind":"blocked","text":"x","body":"<b>","content_type":"text/html"`, "content_type_defaulted:content_type", func(e store.AttentionEvent) bool { return e.ContentType == "text/plain" && e.Body == "<b>" }},
		"id malformed":         {`"kind":"blocked","text":"x","id":"abc"`, "id_replaced:id", func(e store.AttentionEvent) bool { return len(e.EventID) == 32 }},
		"unknown field":        {`"kind":"blocked","text":"x","txet":"y","title":"z"`, "field_ignored:title,field_ignored:txet", nil},
		"expected bad":         {`"kind":"blocked","text":"x","expected_at":"noon"`, "field_ignored:expected_at", func(e store.AttentionEvent) bool { return e.ExpectedAt.IsZero() }},
		"expected in ms":       {fmt.Sprintf(`"kind":"blocked","text":"x","expected_at":%d`, now*1000), "field_ignored:expected_at", nil},
		"ref long":             {`"kind":"blocked","text":"x","ref":"` + strings.Repeat("r", 257) + `"`, "field_truncated:ref", func(e store.AttentionEvent) bool { return len(e.Ref) == 256 }},
		"slightly ahead":       {fmt.Sprintf(`"kind":"blocked","text":"x","occurred_at":%d`, now+299), "", func(e store.AttentionEvent) bool { return e.OccurredAt.Unix() == now }},
		"far ahead":            {fmt.Sprintf(`"kind":"blocked","text":"x","occurred_at":%d`, now+300), "time_replaced:occurred_at", func(e store.AttentionEvent) bool { return e.OccurredAt.Unix() == now }},
		"clock never set":      {`"kind":"blocked","text":"x","occurred_at":12`, "time_replaced:occurred_at", func(e store.AttentionEvent) bool { return e.OccurredAt.Unix() == now }},
		"time wrong type":      {`"kind":"blocked","text":"x","occurred_at":"now"`, "time_replaced:occurred_at", nil},
		"nulls are omissions":  {`"kind":"blocked","text":"x","id":null,"needs":null,"body":null,"ref":null,"content_type":null,"expected_at":null,"occurred_at":null`, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, internalToken)
			r := f.device("{" + c.fields + "}")
			wantResult := "accepted"
			if c.want != "" {
				wantResult = "accepted_with_warnings"
			}
			if r.code != http.StatusAccepted || r.Result != wantResult || codes(r.Warnings) != c.want {
				t.Fatalf("code=%d result=%s warnings=%q, want %q", r.code, r.Result, codes(r.Warnings), c.want)
			}
			for _, w := range r.Warnings {
				if w.Message == "" {
					t.Fatalf("%s has no advice", w.Code)
				}
			}
			if ev := f.onlyOpen().Event; c.check != nil && !c.check(ev) {
				t.Fatalf("unexpected event: %+v", ev)
			}
		})
	}
}

func TestNode_LargeBodyAndLabelAreTruncated(t *testing.T) {
	f := newFixture(t, internalToken)
	src := `"source":{"node":"n","client":"c","session":"s","label":"` + strings.Repeat("ラ", 65) + `","color":"red"}`
	r := f.node(`{"kind":"done","text":"x","body":"` + strings.Repeat("あ", 30000) + `",` + src + `}`)
	if codes(r.Warnings) != "field_ignored:source.color,field_truncated:source.label,field_truncated:body" {
		t.Fatalf("warnings = %q", codes(r.Warnings))
	}
	ev := f.onlyOpen().Event
	if len(ev.Body) > 64*1024 || len(ev.Body) < 64*1024-3 || strings.ContainsRune(ev.Body, '\uFFFD') || len([]rune(ev.Label)) != 64 {
		t.Fatalf("body=%d bytes label=%d runes", len(ev.Body), len([]rune(ev.Label)))
	}
}

func TestResendReturnsTheFirstReceipt(t *testing.T) {
	f := newFixture(t, internalToken)
	msg := `{"id":"` + goodID + `","kind":"blocked"}`
	first := f.device(msg)
	f.device(`{"kind":"running"}`)
	again := f.device(msg)
	if again.code != first.code || again.ID != first.ID || again.Result != first.Result || codes(again.Warnings) != codes(first.Warnings) || first.Result != "accepted_with_warnings" {
		t.Fatalf("first %+v\nagain %+v", first, again)
	}
	if len(f.open()) != 0 {
		t.Fatal("a resend reopened the item")
	}
}

func TestRejections(t *testing.T) {
	f := newFixture(t, internalToken)
	for _, c := range []struct {
		body string
		code int
	}{
		{`not json SECRET`, 400}, {`[]`, 400}, {`null`, 400}, {`{"text":"SECRET"}`, 400}, {`{"kind":"SECRET"}`, 400}, {`{"kind":3}`, 400},
		{`{"kind":"blocked"} trailing`, 400},
		{`{"kind":"blocked","text":"` + strings.Repeat("a", 8*1024) + `"}`, 413},
	} {
		if r := f.device(c.body); r.code != c.code || r.Result != "rejected" || r.Error == "" {
			t.Fatalf("%.30s: %+v", c.body, r)
		}
	}
	rej := f.svc.Rejections()
	if len(rej) == 0 || rej[0].Principal != "device:printer" || !rej[0].At.Equal(f.now) {
		t.Fatalf("rejections = %+v", rej)
	}
	total := 0
	for _, r := range rej {
		total += r.Count
		if strings.Contains(r.Reason, "SECRET") {
			t.Fatal("received content must not be kept")
		}
	}
	if total != 8 {
		t.Fatalf("total = %d, want 8", total)
	}
	if len(f.open()) != 0 {
		t.Fatal("rejected event was stored")
	}
}

func TestRejectionsAreBounded(t *testing.T) {
	f := newFixture(t, internalToken)
	for i := 0; i < 150; i++ {
		f.svc.reject(fmt.Sprintf("device:d%d", i), &Rejected{Status: 400, Reason: "bad"})
	}
	rej := f.svc.Rejections()
	if len(rej) != 100 || rej[0].Principal != "device:d149" || rej[99].Principal != "device:d50" {
		t.Fatalf("len=%d first=%+v", len(rej), rej[0])
	}
}

func TestRateLimit(t *testing.T) {
	f := newFixture(t, internalToken)
	for i := 0; i < 120; i++ {
		if r := f.device(`{"kind":"info","text":"x"}`); r.code != http.StatusAccepted {
			t.Fatalf("request %d: %d", i, r.code)
		}
	}
	f.now = f.now.Add(10 * time.Minute)
	r := f.device(`{"kind":"info","text":"x"}`)
	if r.code != http.StatusTooManyRequests || r.header.Get("Retry-After") != "3000" {
		t.Fatalf("code=%d retry=%q", r.code, r.header.Get("Retry-After"))
	}
	// One noisy sender does not silence the others, and every PC has its own budget.
	msg := func(node string) string {
		return `{"kind":"info","text":"x","source":{"node":"` + node + `","client":"c","session":"s"}}`
	}
	for i := 0; i < 1200; i++ {
		if r := f.node(msg("pc1")); r.code != http.StatusAccepted {
			t.Fatalf("pc1 request %d: %d", i, r.code)
		}
	}
	if r := f.node(msg("pc1")); r.code != http.StatusTooManyRequests {
		t.Fatalf("pc1: %d", r.code)
	}
	if r := f.node(msg("pc2")); r.code != http.StatusAccepted {
		t.Fatalf("pc2: %d", r.code)
	}
	f.now = f.now.Add(50 * time.Minute)
	// A new window opens with a full budget, and that budget is enforced again.
	for i := 0; i < 120; i++ {
		if r := f.device(`{"kind":"info","text":"x"}`); r.code != http.StatusAccepted {
			t.Fatalf("second window, request %d: %d", i, r.code)
		}
	}
	if r := f.device(`{"kind":"info","text":"x"}`); r.code != http.StatusTooManyRequests {
		t.Fatalf("second window is unlimited: %d", r.code)
	}
}

// identifiableNeverRejected (spec/quint/attention.qnt): whatever the content fields hold,
// a known sender with a valid kind gets through.
func TestIdentifiableNeverRejected(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	values := []string{`null`, `""`, `"x"`, `0`, `-1`, `1e300`, `true`, `[]`, `[{"a":1}]`, `{}`, `{"a":{"b":[]}}`, `"\u0000\ud800"`, `"` + strings.Repeat("z", 400) + `"`, `1234567890.5`}
	fields := []string{"id", "needs", "text", "body", "content_type", "ref", "expected_at", "occurred_at", "source", "Kind", "日本語"}
	kinds := []string{"running", "blocked", "failed", "done", "info", "closed"}
	f := newFixture(t, internalToken)
	for i := 0; i < 3000; i++ {
		f.now = f.now.Add(time.Minute)
		kind := kinds[rng.Intn(len(kinds))]
		parts := []string{`"kind":"` + kind + `"`}
		for _, name := range fields {
			if rng.Intn(2) == 0 {
				parts = append(parts, fmt.Sprintf("%q:%s", name, values[rng.Intn(len(values))]))
			}
		}
		rng.Shuffle(len(parts), func(a, b int) { parts[a], parts[b] = parts[b], parts[a] })
		body := "{" + strings.Join(parts, ",") + "}"
		if r := f.device(body); r.code != http.StatusAccepted {
			t.Fatalf("rejected %s: %+v", body, r)
		}
		opens := kind == "blocked" || kind == "failed" || kind == "done"
		if items := f.open(); opens && (len(items) != 1 || items[0].Kind != kind) {
			t.Fatalf("%s did not open its item", body)
		}
	}
}
