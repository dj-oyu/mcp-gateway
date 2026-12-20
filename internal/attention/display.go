package attention

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// A display is a read-only screen in a shared room. It learns that something waits and where,
// not what it is about. See docs/spec/06-attention.md §7.4.

const (
	displayTokenPrefix = "mgv_"
	displayCookie      = "mcp_gateway_display"
	displayCookieLife  = 90 * 24 * time.Hour
	pairingLife        = 10 * time.Minute
	codeAlphabet       = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // Crockford base32: no I, L, O, U

	displayItems   = 20
	displaySources = 50
	displayQuiet   = 24 * time.Hour // silent sources leave the screen after this
)

//go:embed display.html
var displayHTML string

var displayTmpl = template.Must(template.New("display").Parse(displayHTML))

// displayVersion lets a screen that stays open for months notice that its page is outdated.
var displayVersion = shortHash([]byte(displayHTML))

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// pairing is a one-time code waiting to be typed into a screen. It lives in RAM only. With 40
// random bits and ten minutes it cannot be guessed, so failures need no lockout, which would
// only let a stranger block the owner.
type pairing struct {
	codeHash string
	showText bool
	until    time.Time
}

// StartDisplayPairing returns a code for a new screen and when it stops working. A second call
// for the same name replaces the first code.
func (s *Service) StartDisplayPairing(ctx context.Context, name string, showText bool) (string, time.Time, error) {
	if !nameRe.MatchString(name) {
		return "", time.Time{}, ErrDeviceName
	}
	now := s.now()
	tokens, err := s.store.ListAttentionTokens(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	for _, t := range tokens {
		if t.Kind == "display" && t.Name == name && (t.ExpiresAt.IsZero() || t.ExpiresAt.After(now)) {
			return "", time.Time{}, store.ErrAttentionNameTaken
		}
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails since Go 1.24
	for i := range b {
		b[i] = codeAlphabet[b[i]%32]
	}
	p := pairing{codeHash: hashToken(string(b)), showText: showText, until: now.Add(pairingLife)}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pairings[name] = p
	return string(b[:4]) + "-" + string(b[4:]), p.until, nil
}

// takePairing consumes a code.
func (s *Service) takePairing(typed string) (name string, p pairing, ok bool) {
	code := strings.NewReplacer(" ", "", "　", "", "-", "", "O", "0", "I", "1", "L", "1").Replace(strings.ToUpper(typed))
	hash, now := hashToken(code), s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, c := range s.pairings {
		if !now.Before(c.until) {
			delete(s.pairings, n)
		} else if c.codeHash == hash {
			name, p, ok = n, c, true
			delete(s.pairings, n)
		}
	}
	return name, p, ok
}

// IssueDisplayToken creates the credential of a screen that cannot type a code, such as an ESP32.
func (s *Service) IssueDisplayToken(ctx context.Context, name string, showText bool) (string, error) {
	if !nameRe.MatchString(name) {
		return "", ErrDeviceName
	}
	return s.createToken(ctx, displayTokenPrefix, store.AttentionToken{Kind: "display", Name: name, ShowText: showText})
}

// publicName is what may be shown about a source outside the Web UI: its label, or the place.
func publicName(label, sourceID string) string {
	if label != "" {
		return label
	}
	parts := strings.SplitN(sourceID, "/", 3)
	return strings.Join(parts[:min(2, len(parts))], "/")
}

func (s *Service) registerDisplayRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /display", s.handleDisplay)
	mux.HandleFunc("POST /display/pair", s.handleDisplayPair)
	mux.HandleFunc("GET /display/api/state", s.handleDisplayState)
}

// display authenticates a screen, or returns ErrNotFound.
func (s *Service) display(r *http.Request) (store.AttentionToken, error) {
	tok := bearer(r)
	if tok == "" {
		if c, err := r.Cookie(displayCookie); err == nil {
			tok = c.Value
		}
	}
	if !strings.HasPrefix(tok, displayTokenPrefix) || len(tok) != len(displayTokenPrefix)+64 {
		return store.AttentionToken{}, store.ErrNotFound
	}
	return s.store.FindAttentionToken(r.Context(), hashToken(tok), "display", s.now())
}

func (s *Service) handleDisplay(w http.ResponseWriter, r *http.Request) {
	_, err := s.display(r)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeInternalError(w, err)
		return
	}
	renderDisplay(w, http.StatusOK, err == nil, "")
}

func renderDisplay(w http.ResponseWriter, status int, paired bool, problem string) {
	nonce := randomHex(16)
	var buf bytes.Buffer
	if err := displayTmpl.Execute(&buf, map[string]any{
		"Nonce": nonce, "Version": displayVersion, "Paired": paired, "Error": problem,
	}); err != nil {
		writeInternalError(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", fmt.Sprintf(
		"default-src 'none'; style-src 'nonce-%s'; script-src 'nonce-%s'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'", nonce, nonce))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// handleDisplayPair is reachable from the internet. A wrong code costs one lookup in RAM.
func (s *Service) handleDisplayPair(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	name, p, ok := s.takePairing(r.PostFormValue("code"))
	if !ok {
		renderDisplay(w, http.StatusForbidden, false, "コードが違うか、期限が切れています")
		return
	}
	raw, err := s.createToken(r.Context(), displayTokenPrefix, store.AttentionToken{
		Kind: "display", Name: name, ShowText: p.showText, ExpiresAt: s.now().Add(displayCookieLife),
	})
	if errors.Is(err, store.ErrAttentionNameTaken) {
		renderDisplay(w, http.StatusConflict, false, "この名前の画面はすでにあります。コードを作り直してください")
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: displayCookie, Value: raw, Path: "/display", MaxAge: int(displayCookieLife / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/display", http.StatusSeeOther)
}

type displayItem struct {
	Kind         string `json:"kind"`
	Label        string `json:"label"`
	Needs        string `json:"needs"`
	WaitingSince int64  `json:"waiting_since"`
	ExpectedAt   int64  `json:"expected_at,omitempty"`
	Text         string `json:"text,omitempty"` // only where the owner allowed it
}

type displayWork struct {
	Label      string `json:"label"`
	State      string `json:"state"` // running | unknown
	Since      int64  `json:"since"` // for unknown: when it was last heard from
	ExpectedAt int64  `json:"expected_at,omitempty"`
}

type displayState struct {
	Counts  map[string]int `json:"counts"` // all of them, also beyond the listed items
	Items   []displayItem  `json:"items"`
	Working []displayWork  `json:"working"`
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// displayState holds only times that stay fixed, so its ETag changes when the content does.
func (s *Service) displayState(ctx context.Context, showText bool) (displayState, error) {
	now := s.now()
	out := displayState{Counts: map[string]int{"blocked": 0, "failed": 0, "done": 0}, Items: []displayItem{}, Working: []displayWork{}}
	items, err := s.store.ListOpenAttentionItems(ctx)
	if err != nil {
		return out, err
	}
	for _, it := range items {
		out.Counts[it.Kind]++
		if len(out.Items) == displayItems {
			continue
		}
		d := displayItem{
			Kind: it.Kind, Label: publicName(it.Event.Label, it.Event.SourceID), Needs: it.Event.Needs,
			WaitingSince: it.WaitingSince.Unix(), ExpectedAt: unixOrZero(it.Event.ExpectedAt),
		}
		if showText {
			d.Text = it.Event.Text
		}
		out.Items = append(out.Items, d)
	}

	sources, marks, err := s.store.AttentionTimeline(ctx, now.Add(-displayQuiet), displaySources)
	if err != nil {
		return out, err
	}
	for _, src := range sources {
		if src.State != "running" {
			continue
		}
		d := displayWork{Label: publicName(src.Label, src.SourceID), State: "running", Since: src.StateAt.Unix()}
		if now.Sub(src.LastEventAt) > s.staleAfter {
			d.State, d.Since = "unknown", src.LastEventAt.Unix()
		} else if events := marks[src.SourceID]; len(events) > 0 {
			d.ExpectedAt = unixOrZero(events[len(events)-1].ExpectedAt)
		}
		out.Working = append(out.Working, d)
	}
	return out, nil
}

func (s *Service) handleDisplayState(w http.ResponseWriter, r *http.Request) {
	tok, err := s.display(r)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "表示トークンが必要です")
		return
	}
	var state displayState
	if err == nil {
		state, err = s.displayState(r.Context(), tok.ShowText)
	}
	var body []byte
	if err == nil {
		body, err = json.Marshal(state)
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	etag := `"` + shortHash(body) + `"`
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("X-Page-Version", displayVersion)
	h.Set("Cache-Control", "no-store")
	if strings.TrimPrefix(r.Header.Get("If-None-Match"), "W/") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
