package webui

import (
	"bytes"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const historyPageSize = 50

// timelineHours are the selectable windows.
var timelineHours = []int{6, 24, 168}

const defaultHours = 24

//go:embed attention.html
var attentionHTML string

//go:embed mailbox.html
var mailboxHTML string

//go:embed board.html
var boardHTML string

var attentionTmpl = template.Must(template.New("attention").Funcs(template.FuncMap{
	"kind":        func(v string) string { return kindNames[v] },
	"needs":       func(v string) string { return needsNames[v] },
	"place":       place,
	"delivery":    deliveryName,
	"letterKind":  func(v string) string { return letterKinds[v] },
	"eventName":   func(v string) string { return eventNames[v] },
	"wakeOutcome": func(v string) string { return wakeOutcomes[v] },
	"wakeWay":     func(v string) string { return wakeWays[v] },
	"initial":     initial,
	"tint":        tint,
	"snippet":     snippet,
	"join":        func(names []string) string { return strings.Join(names, "、") },
	"iso":         func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"utc":         func(t time.Time) string { return t.UTC().Format("01-02 15:04 UTC") },
}).Parse(attentionHTML + mailboxHTML + boardHTML))

var kindNames = map[string]string{
	"blocked": "確認待ち", "failed": "失敗", "done": "完了", "running": "作業中", "closed": "終了",
	"info": "記録", "unknown": "不明",
}

var needsNames = map[string]string{"decide": "判断", "review": "確認", "hands": "手作業", "info": "情報"}

var resolutionNames = map[string]string{
	"human": "あなたが閉じました", "resumed": "作業が再開しました", "superseded": "新しい知らせに置き換わりました",
	"closed": "送り手が終了しました", "expired": "期限が過ぎました",
}

func deliveryName(v string) string {
	step, state, _ := strings.Cut(v, " ")
	return map[string]string{"push": "通知", "repush": "再通知", "clear": "通知の消去"}[step] + ": " +
		map[string]string{"queued": "送信待ち", "sent": "送信済み", "failed": "失敗", "suppressed": "送信せず"}[state]
}

// place shortens a source ID to where the human has to go: <node> / <client>.
func place(sourceID string) string {
	parts := strings.SplitN(sourceID, "/", 3)
	if len(parts) < 3 {
		return sourceID
	}
	switch parts[0] {
	case "device":
		return "機器"
	case "mcp":
		return "MCP"
	}
	return parts[0] + " / " + parts[1]
}

func (s *Server) registerAttentionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui/attention", s.signedIn(s.handleAttention))
	mux.HandleFunc("GET /ui/attention/history", s.signedIn(s.handleAttentionHistory))
	mux.HandleFunc("GET /ui/attention/event", s.signedIn(s.handleAttentionEvent))
	mux.HandleFunc("GET /ui/attention/devices", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		s.renderDevices(w, r, sess, http.StatusOK, devicesView{})
	}))
	if s.setup != nil {
		mux.HandleFunc("GET /ui/attention/setup", s.signedIn(func(w http.ResponseWriter, _ *http.Request, sess store.UISession) {
			s.renderSetup(w, sess, http.StatusOK, setupView{})
		}))
		mux.HandleFunc("POST /ui/attention/setup", s.handleSetup)
	}
	mux.HandleFunc("POST /ui/attention/items/{id}/resolve", s.handleAttentionResolve)
	mux.HandleFunc("POST /ui/attention/devices", s.handleDeviceIssue)
	mux.HandleFunc("POST /ui/attention/displays", s.handleDisplayIssue)
	mux.HandleFunc("POST /ui/attention/devices/{id}/revoke", s.handleDeviceRevoke) // displays too
}

// signedIn sends a visitor without a session through the login and back to the same page.
func (s *Server) signedIn(next func(http.ResponseWriter, *http.Request, store.UISession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.authenticate(r)
		if !ok {
			http.Redirect(w, r, "/ui/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		next(w, r, sess)
	}
}

// authorizePost checks the session and the CSRF token of a state-changing request.
func (s *Server) authorizePost(w http.ResponseWriter, r *http.Request) (store.UISession, bool) {
	sess, ok := s.authenticate(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return store.UISession{}, false
	}
	given := r.Header.Get("X-CSRF-Token")
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	}
	_ = r.ParseForm()
	if given == "" {
		given = r.PostFormValue("csrf_token")
	}
	if subtle.ConstantTimeCompare([]byte(given), []byte(sess.CSRFToken)) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return store.UISession{}, false
	}
	return sess, true
}

func uiError(w http.ResponseWriter, err error) {
	log.Printf("webui attention: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

type page struct {
	Title, Active string
	Nonce, CSRF   string
	View          any
	Mail          bool   // one of the mailbox pages
	Src           string // for those: where the page can be fetched again
}

// render writes a complete page or an error, never half a page. Received text is escaped by
// html/template; the policy makes sure that nothing else could run even if an escape were missed.
func render(w http.ResponseWriter, sess store.UISession, status int, name, title string, view any) {
	renderPage(w, sess, status, name, page{Title: title, View: view})
}

func renderPage(w http.ResponseWriter, sess store.UISession, status int, name string, p page) {
	nonce, err := randomToken(18)
	if err != nil {
		uiError(w, err)
		return
	}
	p.Active, p.Nonce, p.CSRF = name, nonce, sess.CSRFToken
	var buf bytes.Buffer
	if err := attentionTmpl.ExecuteTemplate(&buf, name, p); err != nil {
		uiError(w, err)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", fmt.Sprintf(
		"default-src 'none'; style-src 'nonce-%s'; script-src 'nonce-%s'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'", nonce, nonce))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// --- list and timeline ---

type openView struct {
	store.AttentionItem
	Waiting string
	Problem string // why the phone did not ring
	Talk    string // where the conversation can be read
}

type detailView struct {
	Event      store.AttentionEvent
	Item       *store.AttentionItem // nil when the event opened no item
	Resolution string
	Warnings   []attention.Warning
	Deliveries []store.AttentionDelivery
	Talk       string
}

// Sources whose conversation mcp-talk can show: <node>/<client>/<session>.
var talkSourceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}/codex/[A-Za-z0-9-]{1,64}$`)

func (s *Server) talkLink(source string) string {
	if s.talkURL == "" || !talkSourceRe.MatchString(source) {
		return ""
	}
	return s.talkURL + "/c/" + source
}

type attentionView struct {
	Items     []openView
	Detail    *detailView
	Missing   bool
	Timeline  timeline
	HoursList []int
	PhoneOff  bool
}

func (s *Server) handleAttention(w http.ResponseWriter, r *http.Request, sess store.UISession) {
	ctx, now := r.Context(), s.now()
	v := attentionView{HoursList: timelineHours, PhoneOff: !s.phoneOn}
	items, err := s.store.ListOpenAttentionItems(ctx)
	if err != nil {
		uiError(w, err)
		return
	}
	for _, it := range items {
		deliveries, err := s.store.ListAttentionDeliveries(ctx, it.ItemID)
		if err != nil {
			uiError(w, err)
			return
		}
		o := openView{AttentionItem: it, Waiting: duration(now.Sub(it.WaitingSince)), Talk: s.talkLink(it.Event.SourceID)}
		for _, d := range deliveries {
			if d.State == "sent" {
				o.Problem = ""
				break
			}
			if d.LastError != "" {
				o.Problem = d.LastError
			}
		}
		v.Items = append(v.Items, o)
	}

	if id := r.URL.Query().Get("item"); id != "" {
		it, err := s.store.GetAttentionItem(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			v.Missing = true
		} else {
			if err == nil {
				v.Detail, err = s.detail(r, it.Event, &it)
			}
			if err != nil {
				uiError(w, err)
				return
			}
		}
	}

	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if !slices.Contains(timelineHours, hours) {
		hours = defaultHours
	}
	sources, marks, err := s.store.AttentionTimeline(ctx, now.Add(-time.Duration(hours)*time.Hour), timelineSources+1)
	if err != nil {
		uiError(w, err)
		return
	}
	v.Timeline = buildTimeline(sources, marks, now, hours, s.attentionStale)

	title := "ベル"
	if len(items) > 0 {
		title = fmt.Sprintf("(%d) %s", len(items), title)
	}
	render(w, sess, http.StatusOK, "list", title, v)
}

func (s *Server) detail(r *http.Request, ev store.AttentionEvent, it *store.AttentionItem) (*detailView, error) {
	d := &detailView{Event: ev, Item: it, Talk: s.talkLink(ev.SourceID)}
	if err := json.Unmarshal([]byte(ev.WarningsJSON), &d.Warnings); err != nil {
		return nil, fmt.Errorf("stored warnings: %w", err)
	}
	if it != nil {
		d.Resolution = resolutionNames[it.Resolution]
		var err error
		if d.Deliveries, err = s.store.ListAttentionDeliveries(r.Context(), it.ItemID); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func (s *Server) handleAttentionResolve(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authorizePost(w, r); !ok {
		return
	}
	// false means it was closed already, which is just as good.
	_, err := s.store.ResolveAttentionItem(r.Context(), r.PathValue("id"), s.now())
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		uiError(w, err)
		return
	}
	http.Redirect(w, r, "/ui/attention", http.StatusSeeOther)
}

// --- history ---

type historyEntry struct {
	store.AttentionLogEntry
	Link     string
	Warnings int
}

type historyView struct {
	Entries    []historyEntry
	Rejections []attention.Rejection // first page only
	Next       string
}

func (s *Server) handleAttentionHistory(w http.ResponseWriter, r *http.Request, sess store.UISession) {
	var v historyView
	var before time.Time
	var row int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		at, id, _ := strings.Cut(raw, ".")
		sec, err1 := strconv.ParseInt(at, 10, 64)
		n, err2 := strconv.ParseInt(id, 10, 64)
		if err1 != nil || err2 != nil {
			http.Error(w, "bad cursor", http.StatusBadRequest)
			return
		}
		before, row = time.Unix(sec, 0), n
	} else {
		v.Rejections = s.attn.Rejections()
	}
	entries, err := s.store.ListAttentionEvents(r.Context(), before, row, historyPageSize+1)
	if err != nil {
		uiError(w, err)
		return
	}
	if len(entries) > historyPageSize {
		entries = entries[:historyPageSize]
		last := entries[historyPageSize-1]
		v.Next = fmt.Sprintf("/ui/attention/history?before=%d.%d", last.Event.ReceivedAt.Unix(), last.RowID)
	}
	for _, en := range entries {
		var warnings []attention.Warning
		if err := json.Unmarshal([]byte(en.Event.WarningsJSON), &warnings); err != nil {
			uiError(w, fmt.Errorf("stored warnings: %w", err))
			return
		}
		link := "/ui/attention/event?" + url.Values{"principal": {en.Event.Principal}, "id": {en.Event.EventID}}.Encode()
		v.Entries = append(v.Entries, historyEntry{en, link, len(warnings)})
	}
	render(w, sess, http.StatusOK, "history", "履歴", v)
}

func (s *Server) handleAttentionEvent(w http.ResponseWriter, r *http.Request, sess store.UISession) {
	q := r.URL.Query()
	en, err := s.store.GetAttentionEvent(r.Context(), q.Get("principal"), q.Get("id"))
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var item *store.AttentionItem
	if err == nil && en.ItemID != "" {
		var it store.AttentionItem
		it, err = s.store.GetAttentionItem(r.Context(), en.ItemID)
		item = &it
	}
	var d *detailView
	if err == nil {
		d, err = s.detail(r, en.Event, item)
	}
	if err != nil {
		uiError(w, err)
		return
	}
	render(w, sess, http.StatusOK, "event", "知らせの詳細", d)
}

// --- devices ---

type devicesView struct {
	Devices  []store.AttentionToken
	Displays []store.AttentionToken
	NewName  string
	// One of these is set, in this response only.
	NewToken, NewCode, NewDisplayToken string
	CodeUntil                          time.Time
	Issuer                             string
	Error, DisplayError                string
}

func (s *Server) renderDevices(w http.ResponseWriter, r *http.Request, sess store.UISession, status int, v devicesView) {
	tokens, err := s.store.ListAttentionTokens(r.Context())
	if err != nil {
		uiError(w, err)
		return
	}
	for _, t := range tokens {
		if t.Kind == "device" {
			v.Devices = append(v.Devices, t)
		} else {
			v.Displays = append(v.Displays, t)
		}
	}
	v.Issuer = s.issuer
	render(w, sess, status, "devices", "機器", v)
}

func (s *Server) handleDeviceIssue(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	v := devicesView{NewName: strings.TrimSpace(r.PostFormValue("name"))}
	var err error
	v.NewToken, err = s.attn.IssueDeviceToken(r.Context(), v.NewName)
	status := http.StatusOK
	if err != nil {
		if status, v.Error = issueProblem(err); status == http.StatusInternalServerError {
			uiError(w, err)
			return
		}
	}
	s.renderDevices(w, r, sess, status, v)
}

func issueProblem(err error) (int, string) {
	switch {
	case errors.Is(err, attention.ErrDeviceName):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, store.ErrAttentionNameTaken):
		return http.StatusConflict, "この名前は使用中です。発行し直すときは、先に今のものを失効させてください"
	}
	return http.StatusInternalServerError, ""
}

// handleDisplayIssue connects a screen: by a code to type there, or by a token for small boards.
func (s *Server) handleDisplayIssue(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	v := devicesView{NewName: strings.TrimSpace(r.PostFormValue("name"))}
	showText := r.PostFormValue("show_text") == "1"
	var err error
	if r.PostFormValue("how") == "token" {
		v.NewDisplayToken, err = s.attn.IssueDisplayToken(r.Context(), v.NewName, showText)
	} else {
		v.NewCode, v.CodeUntil, err = s.attn.StartDisplayPairing(r.Context(), v.NewName, showText)
	}
	status := http.StatusOK
	if err != nil {
		if status, v.DisplayError = issueProblem(err); status == http.StatusInternalServerError {
			uiError(w, err)
			return
		}
	}
	s.renderDevices(w, r, sess, status, v)
}

func (s *Server) handleDeviceRevoke(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authorizePost(w, r); !ok {
		return
	}
	err := s.store.RevokeAttentionToken(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		uiError(w, err)
		return
	}
	http.Redirect(w, r, "/ui/attention/devices", http.StatusSeeOther)
}
