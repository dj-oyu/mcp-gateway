package talk

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMachinesSayWhichVersionTheyRun(t *testing.T) {
	w := newWorld(t)
	w.s.cfg.Setup = t.TempDir()
	w.first()
	key := w.join("pyramid")
	w.join("quiet")
	const a, b = "-00000000000000aa", "-00000000000000bb"
	hands := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(w.s.cfg.Setup, "version.txt"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shown := func() map[string]any {
		t.Helper()
		out := map[string]any{}
		for _, n := range w.must(200, "GET", "/api/me", nil)["nodes"].([]any) {
			m := n.(map[string]any)
			out[text(m["name"])] = m["version"]
		}
		if out["quiet"] != nil {
			t.Error("a machine that never called has a version", out["quiet"])
		}
		return out
	}
	// A question is waiting, so that the call comes back at once.
	calls := func(body any) {
		t.Helper()
		waiting := w.ask("/api/nodes/pyramid/codex")
		code, q := call(w.nodes, "POST", "/node/poll", key, nil, body)
		for code == 204 {
			code, q = call(w.nodes, "POST", "/node/poll", key, nil, body)
		}
		if code != 200 {
			t.Fatal(code, q)
		}
		call(w.nodes, "POST", "/node/answer/"+text(q["id"]), key, nil, map[string]any{"ok": map[string]any{}})
		<-waiting
	}
	is := func(at float64, state string) {
		t.Helper()
		v, _ := shown()["pyramid"].(map[string]any)
		if got, _ := v["at"].(float64); v == nil || got != at || text(v["state"]) != state {
			t.Errorf("got %v, want %v %q", v, at, state)
		}
	}
	if v := shown()["pyramid"]; v != nil {
		t.Error("known before it called", v)
	}
	w.online(key)
	is(0, "") // nothing to compare with
	hands("1797000100" + a + "\r\n")
	is(0, "old") // one from before this says nothing
	calls(map[string]string{"build": "1797000000" + b})
	is(1797000000, "old")
	calls(map[string]string{"build": "1797000200" + b})
	is(1797000200, "other")
	calls(map[string]string{"build": "1797000000" + a}) // the same source, built at another time
	is(1797000000, "same")
	hands("1797000300" + b) // followed without a restart
	is(1797000000, "old")
	calls(map[string]string{"build": "<b>1797000000" + b})
	is(0, "old")
	calls(nil)
	is(0, "old")
	hands("nonsense")
	is(0, "")
}
