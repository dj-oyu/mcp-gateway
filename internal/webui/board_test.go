package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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

func TestBoardUI_TheOwnerKeepsItInOrder(t *testing.T) {
	f, box := newMailboxUI(t)
	const evil = `"><script>alert(1)</script><img src=x onerror=alert(2)>`
	inOrder(t, f.get("/ui/mailbox"), `href="/ui/mailbox/board"`)
	inOrder(t, f.get("/ui/mailbox/board"), "まだ書き込みはありません")
	id := boardID(t, box, "muse", map[string]any{"title": "管理人の訂正" + evil, "body": "5V " + evil})
	path := "/ui/mailbox/board/" + id

	// A title that sounds like the owner is shown as the agent's.
	list := f.get("/ui/mailbox/board")
	inOrder(t, list, `href="`+path+`"`, "muse が書いた")
	if strings.Contains(list, `class="human"`) || strings.Contains(list, `class="fixed"`) {
		t.Fatal("a post of an agent looks like the owner's")
	}

	if rec := f.post(path+"/correction", url.Values{"version": {"1"}, "body": {"3.3V が正しい " + evil}}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path {
		t.Fatalf("correct = %d %s", rec.Code, rec.Body)
	}
	boardID(t, box, "claude", map[string]any{"id": id, "version": 1, "body": "second"})
	inOrder(t, f.get(path), `data-version="2"`, "管理人の訂正", "版 1 に対して", "3.3V が正しい", "<b>claude</b>", "second", "版 2</a><b>claude</b>", "版 1</a><b>muse</b>", `name="version" value="2"`)
	inOrder(t, f.get(path+"?version=1"), "古い版（版 1）", "3.3V が正しい", "<b>muse</b>", "5V ")
	if strings.Contains(f.get(path+"?version=1"), `id="correct"`) {
		t.Fatal("a correction can be written while looking at an old version")
	}
	inOrder(t, f.get("/ui/mailbox/board"), "claude が更新（版 2）")
	inOrder(t, f.get("/ui/mailbox/board?q=3.3v"), path)
	inOrder(t, f.get("/ui/mailbox/board?q="+url.QueryEscape(evil+"zzz")), "に合う書き込みはありません")

	if rec := f.post("/ui/mailbox/announcements", url.Values{"body": {"COM4 は故障中 " + evil}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("announce = %d", rec.Code)
	}
	if _, err := box.Call(context.Background(), "muse", "show", nil); err != nil {
		t.Fatal(err)
	}
	inOrder(t, f.get("/ui/mailbox/board"), "管理人からのお知らせ", "COM4 は故障中", "渡した: muse", "まだ来ていない: claude")
	for _, p := range []string{path, "/ui/mailbox/board", "/ui/mailbox/board?q=" + url.QueryEscape(evil)} {
		body := f.get(p)
		if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img") || !strings.Contains(body, "alert(1)") || strings.Contains(body, " style=") {
			t.Fatalf("%s:\n%s", p, body)
		}
	}

	// What was typed is not lost when it is refused.
	long := strings.Repeat("あ", mailbox.MaxHumanRunes+1)
	for _, p := range []string{path + "/correction", "/ui/mailbox/announcements"} {
		rec := f.post(p, url.Values{"version": {"2"}, "body": {long}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), long) || !strings.Contains(rec.Body.String(), fmt.Sprint(mailbox.MaxHumanRunes)) ||
			!strings.Contains(rec.Body.String(), `data-src="/ui/mailbox/board`) {
			t.Fatalf("%s = %d", p, rec.Code)
		}
	}

	pinned, _ := box.Announcements(context.Background())
	for _, step := range []struct{ path, location string }{
		{path + "/correction/delete", path},
		{path + "/delete", "/ui/mailbox/board"},
		{"/ui/mailbox/announcements/" + pinned[0].ID + "/delete", "/ui/mailbox/board"},
	} {
		if rec := f.post(step.path, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != step.location {
			t.Fatalf("%s = %d %s", step.path, rec.Code, rec.Header().Get("Location"))
		}
		if rec := f.post(step.path, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("%s twice = %d", step.path, rec.Code)
		}
	}
	if rec := f.do("GET", path, nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("a deleted post = %d", rec.Code)
	}
	if page := f.get("/ui/mailbox/board"); strings.Contains(page, "COM4") || strings.Contains(page, id) {
		t.Fatal("something is left")
	}
}
