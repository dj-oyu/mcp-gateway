package setup

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fixture struct {
	t   *testing.T
	svc *Service
	srv *httptest.Server
	now time.Time
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, now: time.Unix(1_800_000_000, 0)}
	dir := t.TempDir()
	for _, n := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("content of "+n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "other"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.svc = New(Config{GatewayURL: "http://100.64.0.1:9780", InternalToken: "s3cret-value", Dir: dir, Clock: func() time.Time { return f.now }})
	mux := http.NewServeMux()
	f.svc.RegisterInternalRoutes(mux)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) ask(method, path, body string) (int, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestACodeWorksOnceAndOnlyForAWhile(t *testing.T) {
	f := newFixture(t)
	code, until := f.svc.NewCode()
	if until.Sub(f.now) != codeLife {
		t.Fatal(until)
	}
	if st, body := f.ask("POST", "/setup/redeem", code+"x"); st != 403 || strings.Contains(body, "s3cret-value") {
		t.Fatal(st, body)
	}
	if st, body := f.ask("POST", "/setup/redeem", code+"\n"); st != 200 || body != "s3cret-value\n" {
		t.Fatal(st, body)
	}
	if st, _ := f.ask("POST", "/setup/redeem", code); st != 403 {
		t.Fatal("a code worked twice")
	}
	late, _ := f.svc.NewCode()
	f.now = f.now.Add(codeLife)
	if st, _ := f.ask("POST", "/setup/redeem", late); st != 403 {
		t.Fatal("an old code worked")
	}
	if st, _ := f.ask("POST", "/setup/redeem", ""); st != 403 {
		t.Fatal("an empty code worked")
	}
	if st, _ := f.ask("GET", "/setup/redeem", ""); st == 200 {
		t.Fatal("GET must not redeem")
	}
}

func TestCodesDoNotPileUp(t *testing.T) {
	f := newFixture(t)
	first, _ := f.svc.NewCode()
	for range maxCodes {
		f.now = f.now.Add(time.Second)
		f.svc.NewCode()
	}
	if len(f.svc.codes) != maxCodes {
		t.Fatal(len(f.svc.codes))
	}
	if st, _ := f.ask("POST", "/setup/redeem", first); st != 403 {
		t.Fatal("the oldest code should be gone")
	}
}

func TestScriptsHoldNoSecretAndFilesAreAFixedList(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"install.sh", "install.ps1"} {
		st, body := f.ask("GET", "/setup/"+name, "")
		if st != 200 || strings.Contains(body, "s3cret-value") || !strings.Contains(body, "http://100.64.0.1:9780") || strings.Contains(body, "@GATEWAY@") || strings.Contains(body, "@CODE@") {
			t.Fatal(name, st, body)
		}
		if strings.HasPrefix(body, "\ufeff") || (name == "install.sh" && strings.Contains(body, "\r")) {
			t.Fatal(name, "would not run")
		}
	}
	for _, n := range files {
		if st, body := f.ask("GET", "/setup/files/"+n, ""); st != 200 || body != "content of "+n {
			t.Fatal(n, st, body)
		}
	}
	for _, p := range []string{"other", "..%2Fother", "", "%2e%2e/other"} {
		if st, _ := f.ask("GET", "/setup/files/"+p, ""); st == 200 {
			t.Fatal(p, "was served")
		}
	}
}

func TestDownloadedScriptsCarryCodeAndName(t *testing.T) {
	f := newFixture(t)
	sh, name, err := f.svc.Script("linux", "CODE1", "my-pc")
	if err != nil || name != "install-mcp-node-agent.sh" || !strings.Contains(string(sh), "CODE='CODE1'") || !strings.Contains(string(sh), "NAME='my-pc'") {
		t.Fatal(err, name, string(sh))
	}
	ps, name, err := f.svc.Script("windows", "CODE1", "")
	if err != nil || name != "install-mcp-node-agent.ps1" || !strings.HasPrefix(string(ps), "\ufeff") || !strings.Contains(string(ps), "$Code = 'CODE1'") || !strings.Contains(string(ps), "$Name = ''") {
		t.Fatal(err, name, string(ps))
	}
	for _, bad := range []string{"My-PC", "a b", "x'; rm -rf ~; '", "-a", strings.Repeat("a", 33)} {
		if _, _, err := f.svc.Script("linux", "C", bad); err != ErrName {
			t.Fatal(bad, err)
		}
	}
	if _, _, err := f.svc.Script("beos", "C", ""); err == nil {
		t.Fatal("unknown system")
	}
}

func TestProblemSaysWhatIsMissing(t *testing.T) {
	f := newFixture(t)
	if p := f.svc.Problem(); p != "" {
		t.Fatal(p)
	}
	if err := os.Remove(filepath.Join(f.svc.cfg.Dir, files[0])); err != nil {
		t.Fatal(err)
	}
	if p := f.svc.Problem(); !strings.Contains(p, files[0]) {
		t.Fatal(p)
	}
	if p := New(Config{InternalToken: "x"}).Problem(); !strings.Contains(p, "GW_INTERNAL_URL") {
		t.Fatal(p)
	}
	noToken := New(Config{GatewayURL: "http://h:1"})
	if p := noToken.Problem(); !strings.Contains(p, "GW_INTERNAL_TOKEN") {
		t.Fatal(p)
	}
}
