package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
)

func boardID(t *testing.T, box *mailbox.Service, from string, args map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(args)
	out, err := box.Call(context.Background(), from, "board_write", raw)
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`brd_[0-9a-f]{16}`).FindString(out)
}

func boardOf(t *testing.T, f *attUI, key string) boardView {
	return data[boardView](t, f, "/board"+key, 200)
}
func postOf(t *testing.T, f *attUI, key string) postView {
	return data[postView](t, f, "/board/"+key, 200)
}

func TestBoardUI_TheOwnerKeepsItInOrder(t *testing.T) {
	f, box := newMailboxUI(t)
	const evil = `"></script><script>alert(1)</script><img src=x onerror=alert(2)>`
	if v := boardOf(t, f, ""); v.Posts != nil || v.Announcements != nil || v.Max != mailbox.MaxHumanRunes {
		t.Fatalf("%+v", v)
	}
	id := boardID(t, box, "muse", map[string]any{"title": "管理人の訂正" + evil, "body": "5V " + evil})
	path := "/ui/mailbox/board/" + id

	// A title that sounds like the owner is shown as the agent's.
	if v := boardOf(t, f, ""); len(v.Posts) != 1 || v.Posts[0].ID != id || v.Posts[0].Author != "muse" || v.Posts[0].Correction != "" || v.Total != 1 {
		t.Fatalf("%+v", v)
	}

	if rec := f.post(path+"/correction", url.Values{"version": {"1"}, "body": {"3.3V が正しい " + evil}}); rec.Code != http.StatusNoContent {
		t.Fatalf("correct = %d %s", rec.Code, rec.Body)
	}
	boardID(t, box, "claude", map[string]any{"id": id, "version": 1, "body": "second"})
	v := postOf(t, f, id)
	if v.Version != 2 || v.Current != 2 || v.Author != "claude" || v.Body != "second" || v.Correction.About != 1 || !strings.HasPrefix(v.Correction.Body, "3.3V が正しい") ||
		len(v.History) != 2 || v.History[0].Author != "claude" || v.History[1].Version != 1 || v.History[1].Author != "muse" {
		t.Fatalf("%+v", v)
	}
	if v = postOf(t, f, id+"?version=1"); v.Version != 1 || v.Current != 2 || v.Author != "muse" || !strings.HasPrefix(v.Body, "5V ") || v.Correction == nil {
		t.Fatalf("%+v", v)
	}
	if v := boardOf(t, f, "?q=3.3v"); len(v.Posts) != 1 || v.Posts[0].Version != 2 || v.Posts[0].Author != "claude" || !strings.HasPrefix(v.Posts[0].Correction, "3.3V") {
		t.Fatalf("%+v", v)
	}
	if v := boardOf(t, f, "?q="+url.QueryEscape(evil+"zzz")); v.Posts != nil || v.Total != 0 {
		t.Fatalf("%+v", v)
	}

	if rec := f.post("/ui/mailbox/announcements", url.Values{"body": {"COM4 は故障中 " + evil}}); rec.Code != http.StatusNoContent {
		t.Fatalf("announce = %d", rec.Code)
	}
	if _, err := box.Call(context.Background(), "muse", "show", nil); err != nil {
		t.Fatal(err)
	}
	if a := boardOf(t, f, "").Announcements; len(a) != 1 || a[0].Body != "COM4 は故障中 "+evil || !reflect.DeepEqual(a[0].Given, []string{"muse"}) || !reflect.DeepEqual(a[0].Not, []string{"claude"}) || a[0].Read != nil {
		t.Fatalf("%+v", a)
	}
	for _, p := range []string{path, "/ui/mailbox/board", "/ui/mailbox/board?q=" + url.QueryEscape(evil)} {
		body := f.get(p)
		if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img") || !strings.Contains(body, "alert(1)") || strings.Contains(body, " style=") {
			t.Fatalf("%s:\n%s", p, body)
		}
	}

	// A refusal says why. What was typed is still in the page.
	long := strings.Repeat("あ", mailbox.MaxHumanRunes+1)
	for _, p := range []string{path + "/correction", "/ui/mailbox/announcements"} {
		rec := f.post(p, url.Values{"version": {"2"}, "body": {long}})
		if rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Body.String(), `{"error":"`) || !strings.Contains(rec.Body.String(), fmt.Sprint(mailbox.MaxHumanRunes)) {
			t.Fatalf("%s = %d %s", p, rec.Code, rec.Body)
		}
	}

	pinned, _ := box.Announcements(context.Background())
	for _, step := range []string{path + "/correction/delete", path + "/delete", "/ui/mailbox/announcements/" + pinned[0].ID + "/delete"} {
		if rec := f.post(step, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d", step, rec.Code)
		}
		if rec := f.post(step, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("%s twice = %d", step, rec.Code)
		}
	}
	if rec := f.do("GET", "/ui/mailbox/data/board/"+id, nil, true); rec.Code != http.StatusNotFound || !strings.HasSuffix(rec.Body.String(), `"view":null}`) {
		t.Fatalf("a deleted post = %d %s", rec.Code, rec.Body)
	}
	if v := boardOf(t, f, ""); v.Posts != nil || v.Announcements != nil {
		t.Fatal("something is left")
	}
}
