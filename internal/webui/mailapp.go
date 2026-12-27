package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// The mailbox pages are one document. Every address of a page answers with that document and its
// first content; from then on the script in app/ moves between the pages, and reads what they show
// as JSON from the same path below /ui/mailbox/data.

// mailboxScript is app/ and the signals library in one minified file. After a change there:
//
//go:generate go test -run TestMailboxScript_IsBuiltFromItsSource -update .
//go:embed app.min.js
var mailboxScript []byte

// The hash in the name lets browsers keep the file for good, and no longer than it is right.
var (
	mailboxVersion    = scriptVersion(mailboxScript)
	mailboxScriptPath = "/ui/mailbox/app-" + mailboxVersion + ".js"
	mailboxScriptGzip = gzipped(mailboxScript)
)

func scriptVersion(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func gzipped(b []byte) []byte {
	var buf bytes.Buffer
	w, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func (s *Server) handleMailboxScript(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Vary", "Accept-Encoding")
	body := mailboxScript
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		body = mailboxScriptGzip
	}
	_, _ = w.Write(body)
}

// answer is what a page gets, at first inside the document and later on its own.
type answer struct {
	App  string `json:"app"`  // the version of the script that belongs to this server
	CSRF string `json:"csrf"` // of the session that asked
	View any    `json:"view"` // null when there is no such letter or post
}

// mailboxPage serves one kind of page below /ui/mailbox. When view returns ErrNotFound, what it
// returned with it is still shown.
func (s *Server) mailboxPage(mux *http.ServeMux, path string, view func(*http.Request) (any, error)) {
	load := func(w http.ResponseWriter, r *http.Request, sess store.UISession) (answer, int, bool) {
		v, err := view(r)
		status := http.StatusOK
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		} else if err != nil {
			uiError(w, err)
			return answer{}, 0, false
		}
		return answer{mailboxVersion, sess.CSRFToken, v}, status, true
	}
	mux.HandleFunc("GET /ui/mailbox"+path, s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		a, status, ok := load(w, r, sess)
		if !ok {
			return
		}
		raw, err := json.Marshal(a) // escapes <, > and &
		if err != nil {
			uiError(w, err)
			return
		}
		renderPage(w, sess, status, "mailbox", page{Title: "受信箱", View: mailboxDocument{template.JS(raw), mailboxScriptPath}, Mail: true})
	}))
	mux.HandleFunc("GET /ui/mailbox/data"+path, func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.authenticate(r)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if a, status, ok := load(w, r, sess); ok {
			writeJSON(w, status, a)
		}
	})
}

type mailboxDocument struct {
	First  template.JS // an answer
	Script string
}

// mailboxAction is a button or a form of the pages. What the human can put right comes back as 400
// with the reason.
func (s *Server) mailboxAction(do func(*http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.authorizePost(w, r); !ok {
			return
		}
		err := do(r)
		var start mailbox.StartError
		switch {
		case err == nil:
			setSecurityHeaders(w)
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, store.ErrNotFound):
			refuse(w, http.StatusNotFound, "もうありません")
		case errors.Is(err, mailbox.ErrHumanText), errors.Is(err, mailbox.ErrTooManyAnnouncements), errors.As(err, &start):
			refuse(w, http.StatusBadRequest, err.Error())
		default:
			uiError(w, err)
		}
	}
}

func refuse(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]string{"error": reason})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		uiError(w, err)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// iso is empty for the zero time.
func iso(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
