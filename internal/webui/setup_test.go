package webui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dj-oyu/mcp-gateway/internal/setup"
)

func withSetup(t *testing.T, complete bool) *attUI {
	dir := t.TempDir()
	if complete {
		for _, n := range []string{"mcp-node-agent-linux-x86_64", "mcp-node-agent-linux-aarch64", "mcp-node-agent-windows-x86_64.exe", "Run-NodeAgentService.ps1"} {
			if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := newAttUI(t)
	svc := setup.New(setup.Config{GatewayURL: "http://100.64.0.1:9780", InternalToken: "INTERNAL-TOKEN", Dir: dir})
	mux := http.NewServeMux()
	NewServer(Config{IssuerURL: "https://gw.example.test", AllowedGoogleSub: "owner-sub", Store: f.st, OIDC: &fakeOIDC{sub: "owner-sub"},
		Clock: f.ui.now, Registry: f.ui.reg, Attention: f.attn, Setup: svc}).RegisterRoutes(mux)
	svc.RegisterInternalRoutes(mux) // in reality on the other listener
	f.mux = mux
	return f
}

func TestSetup_NeedsTheOwnerAndTheCSRFToken(t *testing.T) {
	f := withSetup(t, true)
	if rec := f.do("GET", "/ui/attention/setup", nil, false); rec.Code != http.StatusFound {
		t.Fatal(rec.Code)
	}
	form := url.Values{"system": {"linux"}, "how": {"file"}}
	if rec := f.do("POST", "/ui/attention/setup", form, false); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "CODE=") {
		t.Fatal(rec.Code, rec.Body)
	}
	if rec := f.do("POST", "/ui/attention/setup", form, true); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "CODE=") {
		t.Fatal(rec.Code, rec.Body)
	}
}

func TestSetup_DownloadedScriptHoldsAWorkingCodeAndNoToken(t *testing.T) {
	f := withSetup(t, true)
	for system, want := range map[string]string{"linux": `CODE='([A-Z2-7]{26})'`, "windows": `\$Code = '([A-Z2-7]{26})'`} {
		rec := f.post("/ui/attention/setup", url.Values{"system": {system}, "how": {"file"}, "name": {"desk-1"}})
		body := rec.Body.String()
		m := regexp.MustCompile(want).FindStringSubmatch(body)
		if rec.Code != 200 || m == nil || strings.Contains(body, "INTERNAL-TOKEN") || !strings.Contains(body, "'desk-1'") {
			t.Fatal(system, rec.Code, body)
		}
		h := rec.Header()
		if !strings.HasPrefix(h.Get("Content-Disposition"), "attachment; filename=\"install-mcp-node-agent.") || h.Get("Cache-Control") != "no-store" {
			t.Fatal(h)
		}
		res := httptest.NewRecorder()
		f.mux.ServeHTTP(res, httptest.NewRequest("POST", "/setup/redeem", strings.NewReader(m[1])))
		if res.Code != 200 || res.Body.String() != "INTERNAL-TOKEN\n" {
			t.Fatal(res.Code, res.Body)
		}
	}
}

func TestSetup_CommandPage(t *testing.T) {
	f := withSetup(t, true)
	body := f.post("/ui/attention/setup", url.Values{"system": {"linux"}, "how": {"command"}, "name": {"desk-1"}}).Body.String()
	if !regexp.MustCompile(`curl -fsSL http://100\.64\.0\.1:9780/setup/install\.sh \| sh -s -- [A-Z2-7]{26} desk-1<`).MatchString(body) {
		t.Fatal(body)
	}
	body = f.post("/ui/attention/setup", url.Values{"system": {"windows"}, "how": {"command"}}).Body.String()
	if !regexp.MustCompile(`install\.ps1\)\)\) -Code [A-Z2-7]{26}<`).MatchString(body) {
		t.Fatal(body)
	}
	rec := f.post("/ui/attention/setup", url.Values{"system": {"linux"}, "how": {"command"}, "name": {`"><script>`}})
	if rec.Code != 400 || strings.Contains(rec.Body.String(), "<script>\"") || strings.Contains(rec.Body.String(), `value=""><script>`) || !strings.Contains(rec.Body.String(), "小文字の英数字") {
		t.Fatal(rec.Code, rec.Body)
	}
	if rec := f.post("/ui/attention/setup", url.Values{"system": {"beos"}}); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
}

func TestSetup_SaysWhatIsMissing(t *testing.T) {
	f := withSetup(t, false)
	if body := f.get("/ui/attention/setup"); !strings.Contains(body, "配布ファイル") || strings.Contains(body, "<form") {
		t.Fatal(body)
	}
	if rec := f.post("/ui/attention/setup", url.Values{"system": {"linux"}}); rec.Code != http.StatusServiceUnavailable {
		t.Fatal(rec.Code)
	}
}
