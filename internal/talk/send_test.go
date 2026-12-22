package talk

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sendPath = "/api/nodes/pyramid/codex/c-1/send"

func message(n int, text string) map[string]any {
	return map[string]any{"id": fmt.Sprintf("M%024d", n), "text": text, "seen": "t-1", "busy": false}
}

func (w *world) post(path string, body any) chan got {
	c := make(chan got, 1)
	go func() { st, out := w.api("POST", path, body); c <- got{st, out} }()
	return c
}

// sender is a signed-in browser with one machine that calls in.
func sender(t *testing.T) (*world, *device, string) {
	w := newWorld(t)
	d := w.first()
	key := w.join("pyramid")
	w.online(key)
	return w, d, key
}

// online makes the machine known as connected, without leaving a call open.
func (w *world) online(key string) {
	w.t.Helper()
	name, err := w.s.store.nodeOf(key)
	if err != nil {
		w.t.Fatal(err)
	}
	w.s.broker.mu.Lock()
	defer w.s.broker.mu.Unlock()
	if w.s.broker.lines[name] == nil {
		w.s.broker.lines[name] = &line{asked: map[string]*request{}, wake: make(chan struct{})}
	}
	w.s.broker.lines[name].seen = w.s.cfg.Clock()
}

func (w *world) queued(name string, n int) {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		w.s.broker.mu.Lock()
		l := w.s.broker.lines[name]
		have := l != nil && len(l.queue) == n
		w.s.broker.mu.Unlock()
		if have {
			return
		}
		if time.Now().After(end) {
			w.t.Fatal("never queued")
		}
	}
}

func (w *world) state(n int) string {
	w.t.Helper()
	return text(w.must(200, "GET", "/api/sends/"+text(message(n, "")["id"]), nil)["state"])
}

func (w *world) answer(key string, id, body any) int {
	st, _ := call(w.nodes, "POST", "/node/answer/"+text(id), key, nil, body)
	return st
}

var submitted = map[string]any{"ok": map[string]string{"outcome": "submitted"}}

func TestReplyReachesItsConversationOnce(t *testing.T) {
	w, _, key := sender(t)
	sent := w.post(sendPath, message(1, "/quit\n続けて"))
	q := <-w.poll(key)
	for k, want := range map[string]any{"op": "send", "client": "codex", "conversation": "c-1", "turn": "t-1", "text": "/quit\n続けて", "id": message(1, "")["id"]} {
		if q.out[k] != want {
			t.Errorf("%s: %v", k, q.out[k])
		}
	}
	if w.state(1) != "handed" {
		t.Error("not handed")
	}
	if st := w.answer(key, q.out["id"], submitted); st != 200 {
		t.Error(st)
	}
	if a := <-sent; a.st != 200 || a.out["state"] != "submitted" || a.out["chars"] != 9.0 || a.out["by"] != "スマホ" {
		t.Error(a)
	}
	// The same ID again, even with another text: the first result, and nothing goes out.
	if out := w.must(200, "POST", sendPath, message(1, "別の文")); out["state"] != "submitted" || out["chars"] != 9.0 {
		t.Error(out)
	}
	w.queued("pyramid", 0)
	// Nor can the machine change its mind.
	w.answer(key, q.out["id"], map[string]any{"problem": map[string]string{"kind": "refused", "why": "x"}})
	if w.state(1) != "submitted" {
		t.Error("a settled send changed")
	}

	stop := message(2, "")
	stopped := w.post("/api/nodes/pyramid/codex/c-1/stop", stop)
	q = <-w.poll(key)
	if q.out["op"] != "stop" || q.out["text"] != nil {
		t.Error(q.out)
	}
	w.answer(key, q.out["id"], map[string]any{"problem": map[string]string{"kind": "refused", "why": "もう終わっています"}})
	if a := <-stopped; a.out["state"] != "refused" || a.out["why"] != "もう終わっています" {
		t.Error(a)
	}
	if list := w.must(200, "GET", "/api/me", nil)["sends"].([]any); len(list) != 2 || list[0].(map[string]any)["op"] != "stop" {
		t.Error(list)
	}
}

func TestTheConversationThatTookThePlaceIsNamed(t *testing.T) {
	w, _, key := sender(t)
	for n, c := range []struct{ next, want any }{{"0199-new", "0199-new"}, {"../../settings", nil}, {nil, nil}} {
		sent := w.post(sendPath, message(n+1, "/clear"))
		q := <-w.poll(key)
		ok := map[string]any{"outcome": "submitted"}
		if c.next != nil {
			ok["next"] = c.next
		}
		w.answer(key, q.out["id"], map[string]any{"ok": ok})
		if a := <-sent; a.out["state"] != "submitted" || a.out["next"] != c.want {
			t.Error(c.next, a.out)
		}
		if again := w.must(200, "GET", "/api/sends/"+text(message(n+1, "")["id"]), nil); again["next"] != c.want {
			t.Error(again)
		}
	}
}

func TestSendingNeedsAFreshPasskeyAndAProperMessage(t *testing.T) {
	w, d, key := sender(t)
	for name, m := range map[string]map[string]any{
		"empty":        message(1, " \n"),
		"short id":     {"id": "x", "text": "a", "seen": "t"},
		"odd id":       {"id": strings.Repeat("/", 26), "text": "a", "seen": "t"},
		"nothing seen": {"id": message(1, "")["id"], "text": "a"},
	} {
		if st, _ := w.api("POST", sendPath, m); st != 400 {
			t.Errorf("%s: %d", name, st)
		}
	}
	w.must(413, "POST", sendPath, message(1, strings.Repeat("a", maxMessage+1)))
	w.must(400, "POST", "/api/nodes/pyramid/codex/c-1/stop", message(1, "text"))
	w.must(404, "POST", "/api/nodes/pyramid/codex/a%20b/send", message(1, "a"))
	w.must(503, "POST", "/api/nodes/nobody/codex/c-1/send", message(1, "a"))
	w.later(verifyWindow + time.Second)
	w.online(key)
	w.must(428, "POST", sendPath, message(1, "a"))
	for op := range sendOps {
		w.must(428, "POST", "/api/nodes/pyramid/codex/c-1/"+op, message(1, ""))
	}
	w.must(404, "GET", "/api/sends/"+text(message(1, "")["id"]), nil) // none of them left a trace
	w.must(200, "POST", "/api/login/finish", w.touch(d, "confirm"))
	sent := w.post(sendPath, message(1, "a"))
	q := <-w.poll(key)
	w.answer(key, q.out["id"], submitted)
	if a := <-sent; a.out["state"] != "submitted" {
		t.Error(a)
	}
	w.token = ""
	w.must(401, "POST", sendPath, message(3, "a"))
	w.must(401, "GET", "/api/sends/"+text(message(1, "")["id"]), nil)
	w.must(401, "GET", "/api/nodes/pyramid/codex/c-1/rules", nil)
}

// gets says what the machine is handed, "" for nothing.
func (w *world) gets(key string) string {
	w.t.Helper()
	name, _ := w.s.store.nodeOf(key)
	// A question behind it, so that the call ends at once either way.
	w.online(key)
	asked := w.ask("/api/nodes/" + name + "/codex")
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		w.s.broker.mu.Lock()
		q := w.s.broker.lines[name].queue
		ready := len(q) > 0 && q[len(q)-1].Op == "conversations"
		w.s.broker.mu.Unlock()
		if ready {
			break
		}
	}
	p := <-w.poll(key)
	if p.out["op"] == "conversations" {
		w.answer(key, p.out["id"], map[string]any{"ok": 1})
		<-asked
		return ""
	}
	rest := <-w.poll(key)
	w.answer(key, rest.out["id"], map[string]any{"ok": 1})
	<-asked
	return text(p.out["id"])
}

func TestNothingLeavesLateOrAfterSigningOut(t *testing.T) {
	for name, c := range map[string]struct {
		do   func(w *world, d *device)
		want string
	}{
		"in time":    {func(w *world, _ *device) { w.later(queueLife) }, "handed"},
		"too late":   {func(w *world, _ *device) { w.later(queueLife + time.Millisecond) }, "expired"},
		"signed out": {func(w *world, _ *device) { w.must(200, "POST", "/api/logout", nil) }, "cancelled"},
		"key revoked": {func(w *world, d *device) {
			w.must(200, "POST", "/api/passkeys/"+b64.EncodeToString(d.id)+"/revoke", nil)
		}, "cancelled"},
		"all revoked": {func(w *world, _ *device) { _ = w.s.RevokeAll() }, "cancelled"},
	} {
		t.Run(name, func(t *testing.T) {
			w, d, key := sender(t)
			// A second browser looks on, with a passkey of its own.
			code := text(w.must(200, "POST", "/api/codes", map[string]string{"kind": "passkey"})["code"])
			pc := newDevice(t)
			_, out := w.enroll(pc, code, "PC")
			w.post(sendPath, message(1, "a"))
			w.queued("pyramid", 1)
			c.do(w, d)
			w.token = text(out["token"])
			if name == "all revoked" {
				w.first()
			}
			if got := w.gets(key); (got != "") != (c.want == "handed") {
				t.Errorf("handed out: %q", got)
			}
			if s := w.state(1); s != c.want {
				t.Errorf("%s, want %s", s, c.want)
			}
		})
	}
}

func TestAnotherMachineGetsNothing(t *testing.T) {
	w, _, key := sender(t)
	desk := w.join("desk")
	w.post(sendPath, message(1, "a"))
	w.queued("pyramid", 1)
	if got := w.gets(desk); got != "" {
		t.Error("the wrong machine got it")
	}
	id := w.gets(key)
	if w.answer(desk, id, submitted); id == "" || w.state(1) != "handed" {
		t.Error("another machine settled it")
	}
	// Removing a machine takes back what waits for it, and one that joins under its name gets nothing.
	w.post(sendPath, message(2, "a"))
	w.queued("pyramid", 1)
	w.must(200, "POST", "/api/nodes/pyramid/remove", nil)
	key = w.join("pyramid")
	if got := w.gets(key); got != "" || w.state(2) != "cancelled" {
		t.Error(got, w.state(2))
	}
}

func TestSilenceIsShownAsUnknownUntilTheMachineSpeaks(t *testing.T) {
	w, _, key := sender(t)
	w.post(sendPath, message(1, "a"))
	q := <-w.poll(key)
	w.answer(key, q.out["id"], "nonsense")
	w.answer(key, q.out["id"], map[string]any{"ok": map[string]string{"outcome": "sure"}})
	if w.state(1) != "handed" {
		t.Error("nonsense was taken for an outcome")
	}
	w.later(handedLife + time.Second)
	if w.state(1) != "unknown" {
		t.Error("not unknown")
	}
	if out := w.must(200, "POST", sendPath, message(1, "a")); out["state"] != "unknown" {
		t.Error("sent again", out)
	}
	w.queued("pyramid", 0)
	w.answer(key, q.out["id"], submitted)
	if w.state(1) != "submitted" {
		t.Error("a late word was lost")
	}
}

func TestMessagesAreNotWrittenToDisk(t *testing.T) {
	w, _, key := sender(t)
	const secret = "a-secret-sentence"
	sent := w.post(sendPath, message(1, secret))
	q := <-w.poll(key)
	w.answer(key, q.out["id"], submitted)
	<-sent
	files, err := filepath.Glob(filepath.Join(filepath.Dir(strings.ReplaceAll(w.s.cfg.DB, "\\", "/")), "*"))
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil && !errors.Is(err, os.ErrPermission) {
			continue // SQLite locks its shared memory on Windows
		}
		if strings.Contains(string(b), secret) {
			t.Error(f, "holds the message")
		}
	}
}

// The calls above never get this far, so the last line of defence is tried by itself.
func TestTheStoreHandsEachSendOutOnce(t *testing.T) {
	w, _, _ := sender(t)
	v, err := w.s.store.session(w.token)
	if err != nil {
		t.Fatal(err)
	}
	q := request{ID: text(message(1, "")["id"]), Op: "send", Client: "codex", Conv: "c", Text: "abc"}
	if fresh, err := w.s.store.accept(v, &q, "pyramid"); !fresh || err != nil {
		t.Fatal(fresh, err)
	}
	q.Text = "another text"
	if fresh, err := w.s.store.accept(v, &q, "desk"); fresh || err != nil {
		t.Error("the same ID was accepted twice", err)
	}
	if s, _ := w.s.store.send(q.ID); s.Chars != 3 || s.Node != "pyramid" {
		t.Error("overwritten", s)
	}
	if !w.s.store.claim(q.ID) || w.s.store.claim(q.ID) {
		t.Error("not handed out exactly once")
	}
}

func TestAnAnswerTravelsLikeAMessage(t *testing.T) {
	w, _, key := sender(t)
	const path = "/api/nodes/pyramid/codex/c-1/answer"
	answer := func(n int, change func(map[string]any)) map[string]any {
		m := message(n, "")
		delete(m, "text")
		m["question"], m["answers"] = "q-1", []map[string]string{{"id": "color", "choice": "青"}, {"id": "size", "note": "中くらい"}}
		if change != nil {
			change(m)
		}
		return m
	}
	for name, change := range map[string]func(map[string]any){
		"no question": func(m map[string]any) { delete(m, "question") },
		"no answers":  func(m map[string]any) { delete(m, "answers") },
		"odd ID":      func(m map[string]any) { m["question"] = "../q" },
		"with text":   func(m map[string]any) { m["text"] = "x" },
	} {
		if st, _ := w.api("POST", path, answer(9, change)); st != 400 {
			t.Error(name, st)
		}
	}
	long := func(m map[string]any) {
		m["answers"] = []map[string]string{{"id": "a", "note": strings.Repeat("x", maxMessage)}}
	}
	if st, _ := w.api("POST", path, answer(9, long)); st != 413 {
		t.Error("too long", st)
	}
	mixed := answer(9, func(m map[string]any) { m["text"] = "x" })
	if st, _ := w.api("POST", sendPath, mixed); st != 400 {
		t.Error("a message with answers", st)
	}

	sent := w.post(path, answer(1, nil))
	q := <-w.poll(key)
	if q.out["op"] != "answer" || q.out["item"] != "q-1" || q.out["turn"] != "t-1" ||
		fmt.Sprint(q.out["answers"]) != "[map[choice:青 id:color] map[id:size note:中くらい]]" {
		t.Error(q.out)
	}
	w.answer(key, q.out["id"], submitted)
	if a := <-sent; a.out["state"] != "submitted" || a.out["op"] != "answer" || a.out["chars"] != 5.0 {
		t.Error(a)
	}
	w.must(200, "POST", path, answer(1, nil))
	w.queued("pyramid", 0)

	read := make(chan got, 1)
	go func() { st, out := w.api("GET", "/api/nodes/pyramid/codex/c-1/question", nil); read <- got{st, out} }()
	q = <-w.poll(key)
	w.answer(key, q.out["id"], map[string]any{"ok": map[string]string{"id": "q-1"}})
	if a := <-read; q.out["op"] != "question" || a.st != 200 || a.out["id"] != "q-1" {
		t.Error(q.out, a)
	}
}

func TestAMessageMayWaitAndBeTakenBack(t *testing.T) {
	w, _, key := sender(t)
	const at = "/api/nodes/pyramid/codex/c-1/"
	settled := func(op string, body map[string]any, want map[string]any) {
		t.Helper()
		sent := w.post(at+op, body)
		q := <-w.poll(key)
		for k, v := range want {
			if q.out[k] != v {
				t.Errorf("%s %s: %v", op, k, q.out[k])
			}
		}
		w.answer(key, q.out["id"], submitted)
		if a := <-sent; a.st != 200 || a.out["state"] != "submitted" || a.out["op"] != op {
			t.Error(op, a)
		}
	}
	settled("queue", message(1, "後でこれも"), map[string]any{"op": "queue", "turn": "t-1", "text": "後でこれも", "item": nil})
	back := message(2, "")
	back["waiting"] = "q-1"
	settled("unqueue", back, map[string]any{"op": "unqueue", "item": "q-1", "text": nil})

	with := func(n int, text, k string, v any) map[string]any {
		m := message(n, text)
		if k != "" {
			m[k] = v
		}
		return m
	}
	for name, c := range map[string]struct {
		op   string
		body map[string]any
	}{
		"empty":               {"queue", with(3, " ", "", nil)},
		"a message with item": {"queue", with(3, "x", "waiting", "q-1")},
		"nothing to take":     {"unqueue", with(3, "", "", nil)},
		"bad item":            {"unqueue", with(3, "", "waiting", "../q")},
		"text on the way":     {"unqueue", with(3, "x", "waiting", "q-1")},
		"named as a question": {"unqueue", with(3, "", "question", "q-1")},
		"stop with item":      {"stop", with(3, "", "waiting", "q-1")},
	} {
		if st, _ := w.api("POST", at+c.op, c.body); st != 400 {
			t.Error(name, st)
		}
	}
	w.queued("pyramid", 0)
}

func TestAMessageCanAskForAModel(t *testing.T) {
	w, _, key := sender(t)
	with := func(n int, model, effort string, busy bool) map[string]any {
		m := message(n, "x")
		m["model"], m["effort"], m["busy"] = model, effort, busy
		return m
	}
	w.post(sendPath, with(1, "gpt-6.3-astra", "high", false))
	if q := (<-w.poll(key)).out; q["model"] != "gpt-6.3-astra" || q["effort"] != "high" {
		t.Error(q)
	}
	for what, m := range map[string]map[string]any{
		"an option":             with(2, "--as-user", "", false),
		"spaces":                with(2, "a b", "", false),
		"too long":              with(2, strings.Repeat("a", 81), "", false),
		"effort alone":          with(2, "", "high", false),
		"odd effort":            with(2, "a", "High!", false),
		"in the middle of work": with(2, "a", "", true),
	} {
		if st, _ := w.api("POST", sendPath, m); st != 400 {
			t.Errorf("%s: %d", what, st)
		}
	}
	// A message that waits is taken up by the app as it is.
	if st, _ := w.api("POST", strings.Replace(sendPath, "/send", "/queue", 1), with(2, "a", "", false)); st != 400 {
		t.Error("queue:", st)
	}
}

func TestPicturesReachTheMachineAndAreNotKept(t *testing.T) {
	w, _, key := sender(t)
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, "PICTURE-PICTURE"...)
	with := func(n int, text string, images ...[]byte) map[string]any {
		m := message(n, text)
		m["images"] = images
		return m
	}
	const talk = "/api/nodes/pyramid/codex/c-1/"
	large := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, maxPicture)...)
	for name, c := range map[string]struct {
		op   string
		body map[string]any
		want int
	}{
		"PNG":         {"send", with(1, "a", jpeg, []byte("\x89PNG\r\n\x1a\n")), 400},
		"script":      {"send", with(1, "a", []byte("<svg onload=x>")), 400},
		"empty":       {"send", with(1, "a", []byte{}), 400},
		"too large":   {"send", with(1, "a", large), 400},
		"too many":    {"send", with(1, "a", jpeg, jpeg, jpeg, jpeg, jpeg), 413},
		"with a stop": {"stop", with(1, "", jpeg), 400},
	} {
		if st, out := w.api("POST", talk+c.op, c.body); st != c.want {
			t.Errorf("%s: %d %v", name, st, out)
		}
	}
	w.queued("pyramid", 0)

	for n, op := range []string{"send", "queue"} {
		sent := w.post(talk+op, with(n+2, "", jpeg, jpeg)) // without words
		q := <-w.poll(key)
		got, _ := q.out["images"].([]any)
		if q.out["op"] != op || len(got) != 2 || text(got[1]) != base64.StdEncoding.EncodeToString(jpeg) {
			t.Error(op, q.out)
		}
		w.answer(key, q.out["id"], submitted)
		if a := <-sent; a.out["state"] != "submitted" || a.out["images"] != 2.0 || a.out["chars"] != 0.0 {
			t.Error(op, a)
		}
	}
	// As many and as large as allowed: the machine reads no answer above 4 MiB.
	most := large[:maxPicture]
	sent := w.post(talk+"send", with(9, strings.Repeat("<", maxMessage), most, most, most, most))
	q := <-w.poll(key)
	if raw, _ := json.Marshal(q.out); len(raw) >= 4<<20 || len(q.out["images"].([]any)) != 4 {
		t.Error("too large for the machine", len(raw))
	}
	w.answer(key, q.out["id"], submitted)
	<-sent
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(w.s.cfg.DB), "*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); bytes.Contains(b, []byte("PICTURE")) {
			t.Error("kept in", f)
		}
	}
}

// The database of a version from before the pictures.
func TestAnOlderDatabaseLearnsToCountPictures(t *testing.T) {
	w := newWorld(t)
	if _, err := w.s.store.db.Exec(`ALTER TABLE sends DROP COLUMN images`); err != nil {
		t.Fatal(err)
	}
	s, err := New(w.s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.store.sends(); err != nil {
		t.Error(err)
	}
}
