package talk

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type world struct {
	t     *testing.T
	s     *Service
	web   http.Handler
	nodes http.Handler
	shift atomic.Int64
	head  map[string]string
	token string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, head: map[string]string{"Tailscale-User-Login": "Me@Example.com"}}
	start := time.Now()
	s, err := New(Config{
		Origin: testOrigin, User: "me@example.com", NodeURL: "http://100.64.0.1:8791",
		DB:    filepath.Join(t.TempDir(), "a b#", "talk.db"),
		Clock: func() time.Time { return start.Add(time.Duration(w.shift.Load())) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	w.s, w.web, w.nodes = s, s.Handler(), s.NodeHandler()
	return w
}

func (w *world) later(d time.Duration) { w.shift.Add(int64(d)) }

func call(h http.Handler, method, path, token string, head map[string]string, body any) (int, map[string]any) {
	var b io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		b = bytes.NewReader(j)
	}
	r := httptest.NewRequest(method, testOrigin+path, b)
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range head {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (w *world) api(method, path string, body any) (int, map[string]any) {
	return call(w.web, method, path, w.token, w.head, body)
}

func (w *world) must(want int, method, path string, body any) map[string]any {
	w.t.Helper()
	code, out := w.api(method, path, body)
	if code != want {
		w.t.Fatalf("%s %s: %d %v, want %d", method, path, code, out, want)
	}
	return out
}

func text(v any) string { s, _ := v.(string); return s }

func raw(challenge any) []byte { b, _ := b64.DecodeString(text(challenge)); return b }

func (w *world) enroll(d *device, code, name string) (int, map[string]any) {
	st, out := w.api("POST", "/api/register/start", map[string]string{"code": code})
	if st != 200 {
		return st, out
	}
	a, c := d.create(raw(out["challenge"]))
	return w.api("POST", "/api/register/finish", map[string]any{"name": name, "auth_data": a, "client_data": c})
}

// touch is what a browser sends after the passkey was used. how: "login" | "confirm"
func (w *world) touch(d *device, how string) map[string]any {
	w.t.Helper()
	a, c, s := d.get(raw(w.must(200, "POST", "/api/"+how+"/start", nil)["challenge"]))
	return map[string]any{"id": b64.EncodeToString(d.id), "auth_data": a, "client_data": c, "signature": s}
}

// first enrolls a device with a code from the console and signs it in.
func (w *world) first() *device {
	w.t.Helper()
	code, _, err := w.s.ConsoleCode()
	if err != nil {
		w.t.Fatal(err)
	}
	d := newDevice(w.t)
	st, out := w.enroll(d, " "+strings.ToLower(code), "スマホ")
	if st != 200 {
		w.t.Fatal(st, out)
	}
	w.token = text(out["token"])
	return d
}

func (w *world) join(name string) string {
	w.t.Helper()
	out := w.must(200, "POST", "/api/codes", map[string]string{"kind": "node", "node": name})
	if out["command"] != "mcp-node-agent talk enable http://100.64.0.1:8791 "+text(out["code"]) {
		w.t.Error(out)
	}
	st, got := call(w.nodes, "POST", "/node/join", "", nil, map[string]any{"code": out["code"]})
	if st != 200 || got["node"] != name {
		w.t.Fatal(st, got)
	}
	return text(got["key"])
}

// A page that stays open compares the version in its own address with the one in every answer.
func TestThePageCanTellThatItIsOld(t *testing.T) {
	w := newWorld(t)
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = w.s.host
		for k, v := range w.head {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		w.web.ServeHTTP(rec, r)
		return rec
	}
	index := get("/settings").Body.String()
	for _, file := range []string{"/app.js", "/markdown.js", "/app.css"} {
		if !strings.Contains(index, `"`+file+"?v="+uiVersion+`"`) {
			t.Error(file, "is loaded without its version")
		}
	}
	for path, want := range map[string]int{"/app.js?v=old": 200, "/api/me": 401} {
		if rec := get(path); rec.Code != want || rec.Header().Get("Talk-Version") != uiVersion || len(uiVersion) != 12 {
			t.Error(path, rec.Code, rec.Header())
		}
	}
}

func TestOnlyTheUsersOwnDevicesGetIn(t *testing.T) {
	w := newWorld(t)
	for _, path := range []string{"/", "/app.js", "/app.css", "/wave.svg", "/crest.svg"} {
		w.must(200, "GET", path, nil)
	}
	for name, head := range map[string]map[string]string{
		"no identity":     {},
		"somebody else":   {"Tailscale-User-Login": "you@example.com"},
		"through Funnel":  {"Tailscale-User-Login": "me@example.com", "Tailscale-Funnel-Request": "?1"},
		"foreign website": {"Tailscale-User-Login": "me@example.com", "Origin": "https://gw.example.ts.net"},
	} {
		for _, path := range []string{"/", "/app.js", "/api/me"} {
			if st, _ := call(w.web, "GET", path, "", head, nil); st != 403 {
				t.Errorf("%s: GET %s = %d", name, path, st)
			}
		}
	}
	r := httptest.NewRequest("GET", "https://rebound.example/", nil)
	r.Header.Set("Tailscale-User-Login", "me@example.com")
	rec := httptest.NewRecorder()
	if w.web.ServeHTTP(rec, r); rec.Code != 403 {
		t.Error("another host name was accepted")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") {
		t.Error(csp)
	}
	// The two entrances share nothing.
	if st, _ := call(w.nodes, "GET", "/api/me", "", w.head, nil); st != 404 {
		t.Error("browser routes on the node entrance", st)
	}
	if st, _ := call(w.web, "POST", "/node/join", "", w.head, map[string]string{}); st != 404 {
		t.Error("node routes on the browser entrance", st)
	}
}

func TestEverythingNeedsASession(t *testing.T) {
	w := newWorld(t)
	w.token = "made-up"
	for _, c := range [][2]string{
		{"GET", "/api/me"}, {"POST", "/api/codes"}, {"POST", "/api/logout"}, {"POST", "/api/confirm/start"},
		{"POST", "/api/passkeys/x/revoke"}, {"POST", "/api/nodes/x/remove"},
		{"GET", "/api/nodes/x/codex"}, {"GET", "/api/nodes/x/codex/y"},
	} {
		w.must(401, c[0], c[1], nil)
	}
	w.first()
	w.later(verifyWindow + time.Second)
	for _, path := range []string{"/api/codes", "/api/passkeys/x/revoke", "/api/nodes/x/remove"} {
		w.must(428, "POST", path, nil)
	}
	token := w.token
	w.token = ""
	w.must(401, "GET", "/api/nodes/n/codex/c/images/t/i/0", nil)
	w.token = token
}

func TestEnrollmentCodes(t *testing.T) {
	w := newWorld(t)
	if st, _ := w.enroll(newDevice(t), "AAAAA-AAAAA", "x"); st != 403 {
		t.Fatal("a guess worked", st)
	}
	old, _, _ := w.s.ConsoleCode()
	code, _, _ := w.s.ConsoleCode()
	if st, _ := w.enroll(newDevice(t), old, "x"); st != 403 {
		t.Fatal("a replaced code worked")
	}
	if st, out := w.enroll(newDevice(t), code, "x"); st != 200 {
		t.Fatal(st, out)
	}
	if st, _ := w.enroll(newDevice(t), code, "x"); st != 403 {
		t.Fatal("a code worked twice")
	}

	// Two devices that both began with the same code: one wins.
	code, _, _ = w.s.ConsoleCode()
	var bodies []map[string]any
	for range 2 {
		a, c := newDevice(t).create(raw(w.must(200, "POST", "/api/register/start", map[string]string{"code": code})["challenge"]))
		bodies = append(bodies, map[string]any{"auth_data": a, "client_data": c})
	}
	w.must(200, "POST", "/api/register/finish", bodies[0])
	w.must(403, "POST", "/api/register/finish", bodies[1])

	code, _, _ = w.s.ConsoleCode()
	w.later(codeLife)
	w.must(403, "POST", "/api/register/start", map[string]string{"code": code})

	w.later(time.Minute)
	for range wrongCodes {
		w.must(403, "POST", "/api/register/start", map[string]string{"code": "BBBBB"})
	}
	code, _, _ = w.s.ConsoleCode()
	w.must(429, "POST", "/api/register/start", map[string]string{"code": code})
	if st, _ := call(w.nodes, "POST", "/node/join", "", nil, map[string]string{"code": code}); st != 429 {
		t.Error("guessing goes on at the node entrance", st)
	}
	w.later(time.Minute)
	if st, _ := call(w.nodes, "POST", "/node/join", "", nil, map[string]string{"code": code}); st != 403 {
		t.Error("a code for a passkey lets a machine in", st)
	}
	w.must(200, "POST", "/api/register/start", map[string]string{"code": code})
}

func TestSignInConfirmAndExpire(t *testing.T) {
	w := newWorld(t)
	d := w.first()
	newCode := map[string]string{"kind": "passkey"}
	w.must(200, "POST", "/api/codes", newCode)
	w.later(verifyWindow + time.Second)
	w.must(200, "GET", "/api/me", nil)
	w.must(428, "POST", "/api/codes", newCode)
	if out := w.must(200, "POST", "/api/login/finish", w.touch(d, "confirm")); out["token"] != "" {
		t.Error("confirming made another session")
	}
	w.must(200, "POST", "/api/codes", newCode)

	// Confirming never prolongs the session.
	w.later(sessionLife - verifyWindow - 2*time.Second)
	w.must(200, "GET", "/api/me", nil)
	w.later(time.Second)
	w.must(401, "GET", "/api/me", nil)

	w.token = text(w.must(200, "POST", "/api/login/finish", w.touch(d, "login"))["token"])
	w.must(200, "GET", "/api/me", nil)
	w.must(200, "POST", "/api/logout", nil)
	w.must(401, "GET", "/api/me", nil)
}

func TestAssertionsCannotBeReused(t *testing.T) {
	w := newWorld(t)
	d := w.first()
	body := w.touch(d, "login")
	w.must(200, "POST", "/api/login/finish", body)
	w.must(403, "POST", "/api/login/finish", body)

	body = w.touch(d, "login")
	w.later(challengeLife)
	w.must(403, "POST", "/api/login/finish", body)

	stranger := newDevice(t)
	w.must(403, "POST", "/api/login/finish", w.touch(stranger, "login"))
	stranger.id = d.id
	w.must(403, "POST", "/api/login/finish", w.touch(stranger, "login"))

	// A confirmation counts only for the session that asked ...
	body, mine := w.touch(d, "confirm"), w.token
	w.token = text(w.must(200, "POST", "/api/login/finish", w.touch(d, "login"))["token"])
	w.must(401, "POST", "/api/login/finish", body)
	w.token = mine

	// ... and only with the passkey that signed in.
	w.must(200, "POST", "/api/login/finish", w.touch(d, "confirm"))
	second := newDevice(t)
	code := text(w.must(200, "POST", "/api/codes", map[string]string{"kind": "passkey"})["code"])
	if st, out := w.enroll(second, code, "PC"); st != 200 {
		t.Fatal(st, out)
	}
	w.must(403, "POST", "/api/login/finish", w.touch(second, "confirm"))

	// A copied key is noticed once its counter falls behind.
	d.count = 5
	w.must(200, "POST", "/api/login/finish", w.touch(d, "login"))
	w.must(403, "POST", "/api/login/finish", w.touch(d, "login"))
	d.count = 0
	w.must(403, "POST", "/api/login/finish", w.touch(d, "login"))
}

func TestRevokedPasskeyIsPowerless(t *testing.T) {
	w := newWorld(t)
	phone := w.first()
	phoneToken := w.token
	code := text(w.must(200, "POST", "/api/codes", map[string]string{"kind": "passkey"})["code"])
	pending := text(w.must(200, "POST", "/api/codes", map[string]string{"kind": "node", "node": "evil"})["code"])
	pc := newDevice(t)
	_, out := w.enroll(pc, code, "PC")
	pcToken := text(out["token"])

	w.token = pcToken
	keys := w.must(200, "GET", "/api/me", nil)["passkeys"].([]any)
	if len(keys) != 2 || keys[0].(map[string]any)["approved_by"] != "" || keys[1].(map[string]any)["approved_by"] != "スマホ" {
		t.Fatal(keys)
	}
	revoke := "/api/passkeys/" + b64.EncodeToString(phone.id) + "/revoke"
	w.must(200, "POST", revoke, nil)
	w.must(404, "POST", revoke, nil)
	w.must(200, "GET", "/api/me", nil)
	if st, _ := call(w.nodes, "POST", "/node/join", "", nil, map[string]string{"code": pending}); st != 403 {
		t.Error("a code of a revoked passkey still works", st)
	}
	w.token = phoneToken
	w.must(401, "GET", "/api/me", nil)
	w.must(403, "POST", "/api/login/finish", w.touch(phone, "login"))

	// Everything lost: the console ends all of them and starts over.
	if err := w.s.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	w.token = pcToken
	w.must(401, "GET", "/api/me", nil)
	w.first()
	w.must(200, "GET", "/api/me", nil)
}

type got struct {
	st  int
	out map[string]any
}

func (w *world) poll(key string) chan got {
	c := make(chan got, 1)
	go func() { st, out := call(w.nodes, "POST", "/node/poll", key, nil, nil); c <- got{st, out} }()
	return c
}

func (w *world) ask(path string) chan got {
	c := make(chan got, 1)
	go func() { st, out := w.api("GET", path, nil); c <- got{st, out} }()
	return c
}

func (w *world) waitOnline(name string) {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Second); !w.s.broker.online(name); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatal(name, "never called in")
		}
	}
}

func TestMachineAnswersForItself(t *testing.T) {
	w := newWorld(t)
	w.first()
	pyramid, desk := w.join("pyramid"), w.join("desk")
	w.must(503, "GET", "/api/nodes/pyramid/codex", nil) // never called in
	w.must(503, "GET", "/api/nodes/nobody/codex", nil)
	if p := <-w.poll("wrong"); p.st != 401 {
		t.Fatal(p)
	}

	polled := w.poll(pyramid)
	w.waitOnline("pyramid")
	asked := w.ask("/api/nodes/pyramid/codex/0199-a?next=cur%201")
	q := <-polled
	if q.st != 200 || q.out["op"] != "history" || q.out["client"] != "codex" || q.out["conversation"] != "0199-a" || q.out["cursor"] != "cur 1" {
		t.Fatal(q)
	}
	path := "/node/answer/" + text(q.out["id"])
	if st, _ := call(w.nodes, "POST", path, desk, nil, map[string]any{"ok": "forged"}); st != 404 {
		t.Error("another machine answered", st)
	}
	if st, _ := call(w.nodes, "POST", path, pyramid, nil, map[string]any{"ok": map[string]any{"items": []int{1}}}); st != 200 {
		t.Error(st)
	}
	if a := <-asked; a.st != 200 || len(a.out["items"].([]any)) != 1 {
		t.Error(a)
	}
	if st, _ := call(w.nodes, "POST", path, pyramid, nil, map[string]any{"ok": 1}); st != 404 {
		t.Error("answered twice", st)
	}

	trouble := func(kind string) any {
		return map[string]any{"problem": map[string]string{"kind": kind, "why": "理由"}}
	}
	for _, c := range []struct {
		say  any
		want int
	}{
		{trouble("offline"), 503}, {trouble("unsupported"), 501}, {trouble("refused"), 502},
		{map[string]any{}, 502}, {"nonsense", 502},
	} {
		asked = w.ask("/api/nodes/pyramid/codex")
		q := <-w.poll(pyramid)
		call(w.nodes, "POST", "/node/answer/"+text(q.out["id"]), pyramid, nil, c.say)
		if a := <-asked; a.st != c.want || text(a.out["error"]) == "" {
			t.Errorf("%v: %v", c.say, a)
		}
	}

	w.must(404, "GET", "/api/nodes/pyramid/codex/..%2Fx", nil)
	w.must(404, "GET", "/api/nodes/PYRAMID/codex", nil)
	w.later(offlineAfter)
	w.must(503, "GET", "/api/nodes/pyramid/codex", nil)
}

func TestPicturesPassThroughAsTheyAre(t *testing.T) {
	w := newWorld(t)
	w.first()
	key := w.join("pyramid")
	png := "\x89PNG\r\n\x1a\nrest"
	send := func(id, kind, body string) int {
		r := httptest.NewRequest("POST", "/node/answer/"+id, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", kind)
		rec := httptest.NewRecorder()
		w.nodes.ServeHTTP(rec, r)
		return rec.Code
	}
	const path = "/api/nodes/pyramid/codex/c1/images/t-1/msg_1/2"
	for _, c := range []struct {
		path, kind, body string
		want             int
	}{
		{path, "image/png", png, 200},
		{path, "image/png", "<script>alert(1)</script>", 502},
		{path, "image/jpeg", png, 502},
		{path, "image/svg+xml", "<svg/>", 502},
		{path, "text/html", "<p>", 502},
		{path, "image/png", png + strings.Repeat("x", maxImage), 502},
		{path, "application/json", `{"ok":"not a picture"}`, 502},
		{path, "application/json", `{"problem":{"kind":"refused","why":"消えました"}}`, 502},
		{"/api/nodes/pyramid/codex/c1", "image/png", png, 502},
	} {
		polled := w.poll(key)
		w.waitOnline("pyramid")
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			r := httptest.NewRequest("GET", c.path, nil)
			r.Host = w.s.host
			r.Header.Set("Tailscale-User-Login", w.s.cfg.User)
			r.Header.Set("Authorization", "Bearer "+w.token)
			rec := httptest.NewRecorder()
			w.web.ServeHTTP(rec, r)
			done <- rec
		}()
		q := <-polled
		if c.path == path && (q.out["op"] != "image" || q.out["turn"] != "t-1" || q.out["item"] != "msg_1" || q.out["n"] != 2.0) {
			t.Fatal(q.out)
		}
		send(text(q.out["id"]), c.kind, c.body)
		rec := <-done
		if rec.Code != c.want {
			t.Errorf("%s %.20q: %d", c.kind, c.body, rec.Code)
		}
		h := rec.Header()
		if rec.Code == 200 && (rec.Body.String() != png || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store") {
			t.Error(h)
		}
	}
	for _, bad := range []string{"t/i/-1", "t/i/x", "t/i/999", "t/..%2Fi/0", "t%20/i/0"} {
		w.must(404, "GET", "/api/nodes/pyramid/codex/c1/images/"+bad, nil)
	}
	w.must(404, "GET", "/api/nodes/pyramid/codex/c1?since=a%20b", nil)
}

func TestOneAnswerPerRequest(t *testing.T) {
	b := newBroker(time.Now)
	r := &request{ID: "x", done: make(chan answer, 1)}
	b.lines["n"] = &line{asked: map[string]*request{"x": r}, wake: make(chan struct{})}
	if !b.answered("n", "x", gone) || b.answered("n", "x", gone) {
		t.Error("the second answer must be refused, not block")
	}
}

func TestRemovedMachineIsCutOffAtOnce(t *testing.T) {
	w := newWorld(t)
	w.first()
	polled := w.poll(w.join("pyramid"))
	w.waitOnline("pyramid")
	w.must(200, "POST", "/api/nodes/pyramid/remove", nil)
	select {
	case p := <-polled:
		if p.st != 401 {
			t.Error(p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the machine is still connected")
	}
	w.must(503, "GET", "/api/nodes/pyramid/codex", nil)

	// Joining again under the same name makes the old key useless.
	a, b := w.join("pyramid"), w.join("pyramid")
	if _, err := w.s.store.nodeOf(a); !errors.Is(err, errUnknown) {
		t.Error("the old key still works")
	}
	if st, _ := call(w.nodes, "POST", "/node/leave", b, nil, nil); st != 200 {
		t.Error(st)
	}
	if p := <-w.poll(b); p.st != 401 {
		t.Error("left, but still known", p)
	}
}

func TestSecretsAreNotStored(t *testing.T) {
	w := newWorld(t)
	w.first()
	key := w.join("pyramid")
	code := text(w.must(200, "POST", "/api/codes", map[string]string{"kind": "passkey"})["code"])
	for _, q := range []string{"SELECT hash FROM sessions", "SELECT key_hash FROM nodes", "SELECT hash FROM codes", "SELECT detail FROM events"} {
		rows, err := all(w.s.store.db, q, func(b *[]byte) []any { return []any{b} })
		if err != nil || len(rows) == 0 {
			t.Fatal(q, err)
		}
		for _, secret := range []string{w.token, key, plainCode(code)} {
			for _, r := range rows {
				if bytes.Contains(r, []byte(secret)) {
					t.Error("stored in the clear:", q)
				}
			}
		}
	}
}
