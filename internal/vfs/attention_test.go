package vfs_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

func TestVFS_Attention(t *testing.T) {
	exec := newTestVFS(t)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	exec.MountAttention(attention.New(attention.Config{Store: st}))
	ctx := attention.WithAgent(context.Background(), "tunnel")

	run := func(cmd, stdin string) string {
		t.Helper()
		res := exec.Exec(ctx, "s", cmd, stdin)
		if res.ExitCode != 0 {
			t.Fatalf("%s: %+v", cmd, res)
		}
		return res.Stdout
	}
	// Every way an agent may look for it leads to the tool.
	for cmd, want := range map[string]string{
		"ls /mcp":                               "attention/",
		"ls /mcp/tools":                         "notify",
		"ls -l /mcp/tools":                      "スマホ",
		"grep -ri phone /mcp/tools":             "/mcp/tools/notify",
		"grep -ri 通知 /mcp/tools":                "/mcp/tools/notify",
		"grep -ri push /mcp/tools":              "/mcp/tools/notify",
		"grep -ri alert /mcp/tools":             "/mcp/tools/notify",
		"find /mcp -name 'noti*'":               "/mcp/tools/notify",
		"find /mcp/attention":                   "/mcp/attention/open",
		"cat /mcp/tools/notify":                 "--kind",
		"/mcp/tools/notify --help":              "--kind running",
		"/mcp/tools/notify -h":                  "--kind running",
		"/mcp/tools/notify":                     "--kind running",
		"/mcp/tools/flash --help | grep server": "esp-broker",
	} {
		if out := run(cmd, ""); !strings.Contains(out, want) {
			t.Errorf("%s: %q not found in\n%s", cmd, want, out)
		}
	}

	run(`/mcp/tools/flash --port COM5 | /mcp/tools/notify --source build --kind done --text "焼き込み完了" --stdin`, "")
	files := strings.Fields(run("ls /mcp/attention", ""))
	if len(files) != 2 {
		t.Fatalf("files = %v", files)
	}
	if out := run("cat /mcp/attention/"+files[1], ""); !strings.Contains(out, "COM5") {
		t.Fatalf("piped output must become the body: %s", out)
	}
	if out := run("grep -r 焼き込み /mcp/attention", ""); !strings.Contains(out, "/mcp/attention/open:") {
		t.Fatalf("grep: %s", out)
	}
	if out := run("grep -r 焼き込み /mcp", ""); !strings.Contains(out, "/mcp/attention/open:") {
		t.Fatalf("grep over everything: %s", out)
	}
	for _, bad := range []string{"cat /mcp/attention/nope", "ls /mcp/attention/open/x", `/mcp/tools/notify --kind done`} {
		if res := exec.Exec(ctx, "s", bad, ""); res.ExitCode == 0 {
			t.Errorf("%s must fail", bad)
		}
	}
}
