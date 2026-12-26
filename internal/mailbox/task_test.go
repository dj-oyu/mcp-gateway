package mailbox

import (
	"context"
	"fmt"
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

func (f *fixture) sees(agent string, want ...string) {
	f.t.Helper()
	a := f.call(agent, "show", `{}`)
	if !slices.EqualFunc(a.Agents, want, func(v agentView, n string) bool { return v.Name == n }) {
		f.t.Fatalf("%s sees %+v, want %v", agent, a.Agents, want)
	}
}

func TestEveryoneFindsAndWritesToEveryone(t *testing.T) {
	f := newFixture(t)
	f.sees("claude", "muse", "pi")
	f.sees("muse", "claude", "pi")
	f.sees("pi", "claude", "muse")
	all := []string{"claude", "muse", "pi"}
	for _, from := range all {
		for _, to := range all {
			if from == to {
				f.refused(from, "send", `{"to":"`+to+`","subject":"s","body":"b"}`, "送れません")
				continue
			}
			id := f.call(from, "send", `{"to":"`+to+`","subject":"s","body":"b"}`).ID
			if a := f.call(to, "wait", `{}`); a.Letter.ID != id || a.Letter.From != from || a.Notice != contentNotice {
				t.Fatal(a.raw)
			}
			f.call(to, "reply", `{"id":"`+id+`","body":"ok"}`)
			for _, third := range all {
				if third != from && third != to {
					f.refused(third, "show", `{"id":"`+id+`"}`, "ありません")
				}
			}
			f.call(from, "wait", `{"id":"`+id+`"}`)
		}
	}
}

// Everyone's list follows the file and the Web UI without a restart.
func TestAgentsComeAndGoWhileRunning(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "peers.json")
	seen := ""
	put := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		seen = f.box.checkPeers(ctx, path, seen, os.Getenv)
	}
	put(`{"peers":[{"name":"muse"},{"name":"pi"},{"name":"dots","title":"Dots","description":"調べもの"}]}`)
	f.sees("muse", "claude", "pi", "dots")
	if a := f.call("muse", "show", `{}`); a.Agents[2].Title != "Dots" || a.Agents[2].Description != "調べもの" || a.Agents[2].Reachable || !a.Agents[1].Reachable || !a.Agents[0].Reachable {
		t.Fatalf("%+v", a.Agents)
	}
	f.refused("muse", "send", `{"to":"dots","subject":"s","body":"b"}`, "鍵も接続もない")
	if _, err := f.box.IssueKey(ctx, "dots"); err != nil {
		t.Fatal(err)
	}
	f.call("muse", "send", `{"to":"dots","subject":"s","body":"b"}`)

	if err := f.box.SetStart(ctx, "grok-bot", "https://example.com/hook", "token"); err != nil {
		t.Fatal(err)
	}
	f.sees("dots", "claude", "muse", "pi", "grok-bot")

	put(`{"peers":[{"name":"muse"`) // half written: everything stays
	f.sees("dots", "claude", "muse", "pi", "grok-bot")
	put(`{"peers":[{"name":"muse"},{"name":"dots"}]}`)
	f.sees("dots", "claude", "muse", "grok-bot")
	f.refused("dots", "send", `{"to":"pi","subject":"s","body":"b"}`, "送れません")
	if err := f.box.RemoveStart(ctx, "grok-bot"); err != nil {
		t.Fatal(err)
	}
	f.sees("dots", "claude", "muse")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.box.checkPeers(ctx, path, seen, os.Getenv)
	f.sees("dots", "claude", "muse")
}

// Two agents that answer each other for ever, each time in a new conversation so that its limit
// does not help, stop at the numbers per sender.
func TestLoopBetweenAgentsIsBounded(t *testing.T) {
	f := newFixture(t)
	sent := map[string]int{}
	other := map[string]string{"muse": "pi", "pi": "muse"}
	for minute, turn := 0, "muse"; minute < 24*60; minute++ {
		args := fmt.Sprintf(`{"to":%q,"kind":"notice","subject":"s%d","body":"b"}`, other[turn], minute)
		if _, err := f.try(turn, "send", args); err == nil {
			sent[turn]++
			f.call(other[turn], "wait", `{}`)
			turn = other[turn]
		} else {
			// The limits count everything an agent writes, whoever it is for.
			f.refused(turn, "send", `{"to":"claude","subject":"s","body":"b"}`, "上限")
		}
		f.later(time.Minute)
	}
	if sent["muse"] > 100 || sent["pi"] > 100 || sent["muse"] < 99 {
		t.Fatalf("%v", sent)
	}
}

func TestLoadPeers(t *testing.T) {
	env := map[string]string{
		"GW_MAILBOX_WAKE_URL_GROK_BOT": "https://example.com/hook/SECRET", "GW_MAILBOX_WAKE_KEY_GROK_BOT": "SECRET",
		"GW_MAILBOX_WAKE_URL_PLAIN": "http://example.com/SECRET", "GW_MAILBOX_WAKE_KEY_PLAIN": "SECRET",
	}
	load := func(body string) ([]Peer, error) {
		path := filepath.Join(t.TempDir(), "peers.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadPeers(path, []string{"ignored"}, func(k string) string { return env[k] })
	}
	peers, err := load(`{"peers":[
		{"name":"dots","title":"Dots","skills":["調べもの"],"delivery":"events"},
		{"name":"grok-bot","delivery":"post","wake_every_min":10,"wake_per_day":5},
		{"name":"muse"}],"pairs":[{"from":"dots","to":"gone"}]}`) // pairs of an older file have no effect
	if err != nil || len(peers) != 3 {
		t.Fatalf("%+v %v", peers, err)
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
	} {
		if _, err := load(bad); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if peers, err := LoadPeers("", []string{"muse"}, os.Getenv); err != nil || len(peers) != 1 || peers[0].Delivery != DeliveryPoll {
		t.Fatalf("%+v %v", peers, err)
	}
}
