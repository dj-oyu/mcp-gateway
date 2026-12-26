package vfs_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

type callerKey struct{}

// fakeBox gives a mailbox to the callers whose context says so.
type fakeBox struct{ args []string }

func (fakeBox) Visible(ctx context.Context) bool { return ctx.Value(callerKey{}) != nil }
func (b *fakeBox) AgentCommand(_ context.Context, args []string, stdin string) (string, error) {
	b.args = append(args, stdin)
	return "ran\n", nil
}

func TestVFS_MailboxIsHiddenFromOthers(t *testing.T) {
	exec, box := newTestVFS(t), &fakeBox{}
	exec.MountMailbox(box)
	tool := regexp.MustCompile(`(?m)(^|/)agent\b|^Tool: agent`)
	owner := context.WithValue(context.Background(), callerKey{}, true)
	for _, cmd := range []string{
		"ls /mcp/tools", "ls -l /mcp/tools", "grep -ri mailbox /mcp/tools", "grep -ri 受信箱 /mcp", "find /mcp -name agent",
		"cat /mcp/tools/agent", "/mcp/tools/agent", "/mcp/tools/agent --help", "/mcp/tools/agent send --help",
	} {
		if res := exec.Exec(owner, "s", cmd, ""); res.ExitCode != 0 || !tool.MatchString(res.Stdout) {
			t.Errorf("%s for the owner of the box: %+v", cmd, res)
		}
		if res := exec.Exec(context.Background(), "s", cmd, ""); tool.MatchString(res.Stdout) {
			t.Errorf("%s tells others about the box:\n%s", cmd, res.Stdout)
		}
	}
	if box.args != nil {
		t.Fatalf("help must run nothing, ran %q", box.args)
	}
	if res := exec.Exec(context.Background(), "s", "/mcp/tools/agent show", ""); res.ExitCode != 127 || box.args != nil {
		t.Fatalf("a hidden tool ran: %+v", res)
	}
	if res := exec.Exec(owner, "s", `/mcp/tools/agent send --subject "a b" --stdin`, "body"); res.Stdout != "ran\n" || strings.Join(box.args, "|") != "send|--subject|a b|--stdin|body" {
		t.Fatalf("%+v %q", res, box.args)
	}
}
