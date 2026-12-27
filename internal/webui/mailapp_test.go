package webui

import (
	"bytes"
	"compress/gzip"
	"flag"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
)

var update = flag.Bool("update", false, "write app.min.js from the sources in app/")

// buildMailboxScript makes the one file that the browser gets. Only this test needs esbuild, so
// neither the gateway nor its build has it. Line ends do not matter, whatever a checkout did to them.
func buildMailboxScript(t *testing.T) []byte {
	t.Helper()
	var banner strings.Builder
	for _, lib := range [][2]string{{"@preact/signals-core 1.15.0", "signals-core"}, {"marked 18.4.4", "marked"}} {
		license, err := os.ReadFile("app/vendor/" + lib[1] + ".LICENSE")
		if err != nil {
			t.Fatal(err)
		}
		banner.WriteString("/*! " + lib[0] + "\n" + strings.TrimSpace(lf(string(license))) + "\n*/\n")
	}
	unix := api.Plugin{Name: "line ends", Setup: func(b api.PluginBuild) {
		b.OnLoad(api.OnLoadOptions{Filter: `\.m?js$`}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			raw, err := os.ReadFile(a.Path)
			text := lf(string(raw))
			return api.OnLoadResult{Contents: &text}, err
		})
	}}
	res := api.Build(api.BuildOptions{
		EntryPoints: []string{"app/main.js"}, Bundle: true, Format: api.FormatIIFE, Target: api.ES2022, Charset: api.CharsetUTF8, LogLevel: api.LogLevelWarning,
		MinifySyntax: true, MinifyWhitespace: true, MinifyIdentifiers: true, Plugins: []api.Plugin{unix},
		Banner: map[string]string{"js": strings.TrimSpace(banner.String())}, LegalComments: api.LegalCommentsNone,
	})
	if len(res.Errors) > 0 || len(res.Warnings) > 0 || len(res.OutputFiles) != 1 {
		t.Fatalf("%v %v", res.Errors, res.Warnings)
	}
	return res.OutputFiles[0].Contents
}

func lf(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

func TestMailboxScript_IsBuiltFromItsSource(t *testing.T) {
	want := buildMailboxScript(t)
	if *update {
		if err := os.WriteFile("app.min.js", want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if lf(string(mailboxScript)) != string(want) {
		t.Fatal("app.min.js is not what app/ makes: run go generate ./internal/webui")
	}
	if n := strings.Count(string(want), "Permission is hereby granted"); n != 2 {
		t.Fatalf("the script has %d of the 2 licenses", n)
	}
}

// app/markdown.test.mjs has the examples. The gateway is built without Node, so it may be missing.
func TestMarkdown_JapaneseEmphasisAndNothingButText(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not here")
	}
	if out, err := exec.Command(node, "app/markdown.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// What the agents write reaches the page only as text.
func TestMailboxScript_NeverMakesHTMLOrCode(t *testing.T) {
	bad := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\b|new Function|DOMParser|createContextualFragment|srcdoc`)
	err := filepath.WalkDir("app", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, "js") {
			return err
		}
		raw, err := os.ReadFile(path)
		if m := bad.Find(raw); m != nil {
			t.Errorf("%s has %s", path, m)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMailboxScript_IsServedForGood(t *testing.T) {
	f, _ := newMailboxUI(t)
	page := f.do("GET", "/ui/mailbox", nil, true)
	src := regexp.MustCompile(`<script nonce="([^"]+)" src="(/ui/mailbox/app-[0-9a-f]{16}\.js)"></script>`).FindStringSubmatch(page.Body.String())
	if src == nil {
		t.Fatalf("no script:\n%s", page.Body)
	}
	policy := page.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none';", "script-src 'nonce-" + src[1] + "';", "connect-src 'self';", "form-action 'self';", "base-uri 'none';", "frame-ancestors 'none'", "require-trusted-types-for 'script'", "trusted-types 'none'"} {
		if !strings.Contains(policy, want) {
			t.Fatalf("the policy has no %s: %s", want, policy)
		}
	}
	if strings.Contains(policy, "unsafe") {
		t.Fatal(policy)
	}

	if rec := f.do("GET", src[2], nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("without a session = %d", rec.Code)
	}
	rec := f.do("GET", src[2], nil, true)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), mailboxScript) || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" ||
		rec.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	req := httptest.NewRequest("GET", src[2], nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sess"})
	rec = httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	z, err := gzip.NewReader(rec.Body)
	if err != nil || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal(err, rec.Header())
	}
	if raw, err := io.ReadAll(z); err != nil || !bytes.Equal(raw, mailboxScript) {
		t.Fatal("the compressed script is another one")
	}
	t.Logf("%d bytes, %d compressed", len(mailboxScript), len(mailboxScriptGzip))
}
