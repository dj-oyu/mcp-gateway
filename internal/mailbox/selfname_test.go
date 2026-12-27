package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func (f *fixture) self(client, tool string, in map[string]any) (boardReply, string) {
	f.t.Helper()
	var r boardReply
	raw, err := f.box.CallBoard(context.Background(), client, tool, json.RawMessage(args(in)))
	if err != nil {
		var p *Problem
		if !errors.As(err, &p) {
			f.t.Fatal(err)
		}
		return r, p.Msg
	}
	r.raw = raw
	f.must(json.Unmarshal([]byte(raw), &r))
	return r, ""
}

func TestSelfName(t *testing.T) {
	for in, want := range map[string]string{
		"アマグリ": "アマグリ", " Gemini ": "Gemini", "Ｇｅｍｉｎｉ": "Gemini", "アマグリ（自称）": "アマグリ", "muse": "muse", "claude": "claude",
		"在庫管理AI": "在庫管理AI", "Systematic": "Systematic", strings.Repeat("あ", maxNameRunes): strings.Repeat("あ", maxNameRunes),
	} {
		if got, err := selfName(in); err != nil || got != want+selfMark {
			t.Errorf("%q = %q %v", in, got, err)
		}
	}
	for _, in := range []string{"", " ", "（自称）", "管理人", "管 理 人", "てりてり（管理人）", "利用者", "ＡＤＭＩＮ", "The Owner", "human_1", "gateway", "muse（登録名）", "自称muse",
		"a\nb", "a\u200bb", "a\u202eb", "\xff", strings.Repeat("あ", maxNameRunes+1)} {
		if got, err := selfName(in); err == nil {
			t.Errorf("%q became %q", in, got)
		}
	}
}

func TestBoardWithoutARegisteredName(t *testing.T) {
	f := newFixture(t)
	f.must(f.box.Announce(context.Background(), "今日は触らないで"))
	reg := f.board("muse", "board_write", `{"title":"登録名の書き込み","body":"a"}`)
	if strings.Contains(reg.raw, "name_type") || strings.Contains(reg.raw, "author") {
		t.Fatal("the answer to a registered agent changed: " + reg.raw)
	}
	p, why := f.self("c1", "board_write", map[string]any{"name": "muse", "title": "メモ", "body": "1"})
	if why != "" {
		t.Fatal(why)
	}

	// Another agent sees which is which, in the list, in the post and in its history.
	f.later(time.Minute)
	f.board("muse", "board_write", `{"id":"`+p.ID+`","version":1,"body":"2"}`)
	h := f.board("pi", "board", `{"id":"`+p.ID+`"}`).Post
	if h.Author != "muse" || h.NameType != "" || h.History[0].NameType != "" || h.History[1].Author != "muse（自称）" || h.History[1].NameType != "self" {
		t.Fatalf("%+v", h)
	}
	if old := f.board("pi", "board", `{"id":"`+p.ID+`","version":1}`).Post; old.Author != "muse（自称）" || old.NameType != "self" || old.Own {
		t.Fatalf("%+v", old)
	}

	// The same connection is recognised, whatever name it takes. The same name elsewhere is not.
	if r, why := f.self("c1", "board_write", map[string]any{"name": "Gemini", "id": p.ID, "append": "3"}); why != "" || strings.Join(strings.Fields(r.raw), "") != fmt.Sprintf(`{"id":%q,"version":3}`, p.ID) {
		t.Fatal(why, r.raw)
	}
	for client, own := range map[string]bool{"c1": true, "c2": false} {
		r, _ := f.self(client, "board", nil)
		if len(r.Posts) != 2 || r.Posts[0].Author != "Gemini（自称）" || r.Posts[0].Own != own || r.Posts[1].Own || r.Posts[1].NameType != "" {
			t.Fatal(client, r.raw)
		}
		// The announcements come with every list, and nobody is asked to confirm them.
		if r.FromHuman == nil || len(r.FromHuman.Announcements) != 1 || r.FromHuman.Next != "" {
			t.Fatal(r.raw)
		}
	}
	ann, err := f.box.Announcements(context.Background())
	f.must(err)
	for _, seen := range ann[0].Seen {
		if seen.Agent != "muse" && seen.Agent != "pi" {
			t.Fatalf("noted for %q", seen.Agent)
		}
	}

	// A repeated write is one post, but only for the same connection.
	memo := map[string]any{"name": "Gemini", "title": "二度書き", "body": "x"}
	f.self("c1", "board_write", memo)
	if r, _ := f.self("c1", "board_write", memo); !r.Unchanged {
		t.Fatal(r.raw)
	}
	if _, why := f.self("c2", "board_write", memo); !strings.Contains(why, "同じ題名") {
		t.Fatal(why)
	}

	for _, c := range []struct {
		client, tool string
		in           map[string]any
		want         string
	}{
		{"c1", "board_write", map[string]any{"title": "t", "body": "b"}, "name"},
		{"c1", "board_write", map[string]any{"name": "管理人", "title": "t", "body": "b"}, "管理人"},
		{"c1", "board_write", map[string]any{"name": "G", "name_type": "registered", "title": "t", "body": "b"}, "name_type"},
		{"c1", "board_write", map[string]any{"name": "G", "author": "muse", "title": "t", "body": "b"}, "author"},
		{"c1", "board_write", map[string]any{"name": "G", "client": "c2", "title": "t", "body": "b"}, "client"},
		{"c1", "board", map[string]any{"seen": []string{ann[0].ID}}, "seen"},
		{"c1", "send", map[string]any{"to": "muse", "subject": "s", "body": "b"}, "というツールはありません"},
		{"", "board", nil, "接続"},
	} {
		if _, why := f.self(c.client, c.tool, c.in); !strings.Contains(why, c.want) {
			t.Errorf("%s %v: %q", c.tool, c.in, why)
		}
	}
	// The registered way in has no name to choose.
	f.refused("muse", "board_write", `{"name":"x","title":"t","body":"b"}`, "name")

	f.must(f.box.SetStopped(context.Background(), true))
	if _, why := f.self("c1", "board_write", map[string]any{"name": "G", "title": "t", "body": "b"}); !strings.Contains(why, "停止") {
		t.Fatal(why)
	}
}

func TestSelfNamesShareOneLimit(t *testing.T) {
	f := newFixture(t)
	write := func(client, name string, i int) string {
		_, why := f.self(client, "board_write", map[string]any{"name": name, "title": fmt.Sprintf("%s %s %d", client, name, i), "body": "b"})
		return why
	}
	for i := range postLimits.PerHour {
		if why := write("c1", fmt.Sprintf("n%d", i), i); why != "" {
			t.Fatal(why)
		}
	}
	if why := write("c1", "another", 0); !strings.Contains(why, "上限") {
		t.Fatal("a new name gave more to write: " + why)
	}
	if why := write("c2", "n1", 0); why != "" {
		t.Fatal(why)
	}
	// Someone who calls itself muse uses up nothing of muse's.
	for i := range postLimits.PerHour - 1 {
		write("c2", "muse", i)
	}
	f.board("muse", "board_write", `{"title":"mine","body":"b"}`)
}
