package mailbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestQuestionGoesOnInTheSameTask(t *testing.T) {
	f := newFixture(t)
	id := f.call("claude", "send", `{"to":"muse","subject":"s","body":"b"}`).ID
	f.call("muse", "wait", `{}`)
	if a := f.call("muse", "reply", `{"id":"`+id+`","outcome":"working","body":"始めた"}`); a.State != "received" || !strings.Contains(a.raw, "WORKING") {
		t.Fatal(a.raw)
	}
	if a := f.call("claude", "wait", `{"id":"`+id+`"}`); len(a.Letter.Messages) != 1 || a.Letter.TaskState != "WORKING" || a.Status == "" {
		t.Fatal(a.raw)
	}
	if len(f.phone()) != 0 {
		t.Fatal("progress must not ring the phone")
	}
	if a := f.call("muse", "reply", `{"id":"`+id+`","outcome":"needs_human","body":"PRIVATE?"}`); !strings.Contains(a.raw, "INPUT_REQUIRED") {
		t.Fatal(a.raw)
	}
	if items := f.phone(); len(items) != 1 || strings.Contains(items[0].Event.Text+items[0].Event.Body, "PRIVATE") || !strings.Contains(items[0].Event.Text+items[0].Event.Body, "質問") {
		t.Fatalf("%+v", items)
	}
	if a := f.call("claude", "wait", `{"count_only":true}`); a.New != 1 || strings.Contains(a.raw, "PRIVATE") {
		t.Fatal(a.raw)
	}
	if a := f.call("claude", "wait", `{"id":"`+id+`"}`); a.Letter.TaskState != "INPUT_REQUIRED" || !strings.Contains(a.Status, "利用者に確認") || a.Notice != contentNotice {
		t.Fatal(a.raw)
	}
	if len(f.phone()) != 0 {
		t.Fatal("a question that was read is still on the list")
	}
	f.refused("claude", "reply", `{"id":"`+id+`","outcome":"done","body":"x"}`, "outcome を付けず")
	f.call("claude", "reply", `{"id":"`+id+`","body":"よい"}`)
	f.refused("claude", "reply", `{"id":"`+id+`","body":"もう1つ"}`, "答えを待っていません")
	if a := f.call("muse", "show", `{"id":"`+id+`"}`); strings.Contains(a.raw, "よい") {
		t.Fatalf("read without a lease: %s", a.raw)
	}
	if a := f.call("muse", "wait", `{}`); a.Letter.ID != id || !strings.Contains(a.Status, "続き") || a.Letter.Messages[2].Body != "よい" {
		t.Fatal(a.raw)
	}
	f.call("muse", "reply", `{"id":"`+id+`","outcome":"failed","body":"だめだった"}`)
	if a := f.call("claude", "wait", `{}`); a.Letter.TaskState != "FAILED" || a.Letter.State != "replied" {
		t.Fatal(a.raw)
	}
}

func TestPairsAndCards(t *testing.T) {
	f := newFixture(t)
	f.refused("muse", "send", `{"to":"pi","subject":"s","body":"b"}`, "")
	f.box.pairs[Pair{"muse", "pi"}] = true
	id := f.call("muse", "send", `{"to":"pi","subject":"s","body":"b"}`).ID
	f.refused("pi", "send", `{"to":"muse","subject":"s","body":"b"}`, "")
	f.call("pi", "wait", `{}`)
	f.call("pi", "reply", `{"id":"`+id+`","body":"ok"}`)
	if a := f.call("claude", "show", `{}`); strings.Contains(a.raw, id) || !slices.EqualFunc(a.Agents, []string{"muse", "pi"}, func(v agentView, n string) bool { return v.Name == n }) || a.Agents[0].Title != "Muse" {
		t.Fatal(a.raw)
	}
	if a := f.call("pi", "show", `{}`); len(a.Agents) != 1 || a.Agents[0].Name != "claude" {
		t.Fatal(a.raw)
	}
}

func TestLoadPeers(t *testing.T) {
	env := map[string]string{
		"GW_MAILBOX_WAKE_URL_GROK_BOT": "https://example.com/hook/SECRET", "GW_MAILBOX_WAKE_KEY_GROK_BOT": "SECRET",
		"GW_MAILBOX_WAKE_URL_PLAIN": "http://example.com/SECRET", "GW_MAILBOX_WAKE_KEY_PLAIN": "SECRET",
	}
	load := func(body string) ([]Peer, []Pair, error) {
		path := filepath.Join(t.TempDir(), "peers.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadPeers(path, []string{"ignored"}, func(k string) string { return env[k] })
	}
	peers, pairs, err := load(`{"peers":[
		{"name":"dots","title":"Dots","skills":["調べもの"],"delivery":"events"},
		{"name":"grok-bot","delivery":"post","wake_every_min":10,"wake_per_day":5},
		{"name":"muse"}],"pairs":[{"from":"dots","to":"muse"}]}`)
	if err != nil || len(peers) != 3 || len(pairs) != 1 || pairs[0] != (Pair{"dots", "muse"}) {
		t.Fatalf("%+v %+v %v", peers, pairs, err)
	}
	if p := peers[1]; p.WakeKey != "SECRET" || p.WakeEvery != 10*time.Minute || p.WakePerDay != 5 {
		t.Fatalf("%+v", p)
	}
	if p := peers[2]; p.Delivery != DeliveryPoll || p.WakeEvery != defaultWakeEvery || p.WakePerDay != defaultWakePerDay {
		t.Fatalf("%+v", p)
	}
	for _, bad := range []string{
		`{`, `{"peers":[{"name":"claude"}]}`, `{"peers":[{"name":"human"}]}`, `{"peers":[{"name":"a"},{"name":"a"}]}`,
		`{"peers":[{"name":"a","delivery":"fax"}]}`, `{"peers":[{"name":"a","delivery":"post"}]}`, `{"peers":[{"name":"a","key":"x"}]}`,
		`{"peers":[{"name":"plain","delivery":"post"}]}`, `{"peers":[{"name":"a","wake_per_day":0}]}`, `{"peers":[{"name":"a","wake_every_min":0}]}`,
		`{"peers":[{"name":"a"}],"pairs":[{"from":"a","to":"b"}]}`, `{"peers":[{"name":"a"}],"pairs":[{"from":"a","to":"a"}]}`,
	} {
		if _, _, err := load(bad); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if peers, _, err := LoadPeers("", []string{"muse"}, os.Getenv); err != nil || len(peers) != 1 || peers[0].Delivery != DeliveryPoll {
		t.Fatalf("%+v %v", peers, err)
	}
}
