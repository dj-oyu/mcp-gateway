package webui

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	mailboxListSize = 100
	wakeListSize    = 20
	snippetRunes    = 90

	mailboxPath = "/ui/mailbox"
	agentsPath  = "/ui/mailbox/agents"
)

var letterKinds = map[string]string{"request": "依頼", "notice": "お知らせ"}

var replyOutcomes = map[string]string{"done": "できた", "cannot": "できない", "failed": "試したが失敗した"}

var wakeOutcomes = map[string]string{
	"sending": "送っている途中", "ok": "届いた", "gone": "相手が受け取りをやめた", "timeout": "時間切れ",
	"connection_refused": "つながらない", "tls_error": "証明書の誤り", "http_4xx": "断られた", "http_5xx": "相手側の誤り",
}

var eventNames = map[string]string{"letter.received": "新しい手紙", "letter.replied": "返事と質問"}

var wakeWays = map[string]string{mailbox.DeliveryEvents: "MCP Events", mailbox.DeliveryPost: "鍵付き POST"}

var messageKinds = map[string]string{"progress": "途中経過", "question": "質問", "answer": "質問への答え"}

func (s *Server) registerMailboxRoutes(mux *http.ServeMux) {
	s.registerBoardRoutes(mux)
	mux.HandleFunc("GET "+mailboxPath, s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		s.renderMailbox(w, r, sess, "")
	}))
	mux.HandleFunc("GET /ui/mailbox/letters/{id}", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		s.renderMailbox(w, r, sess, r.PathValue("id"))
	}))
	mux.HandleFunc("GET "+agentsPath, s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		s.renderAgents(w, r, sess, http.StatusOK, agentsView{})
	}))
	mux.HandleFunc("POST /ui/mailbox/letters/{id}/cancel", s.mailboxAction(letterPath, func(r *http.Request) error {
		return s.box.Cancel(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/keys", s.handleAgentKeyIssue)
	mux.HandleFunc("POST /ui/mailbox/keys/{id}/revoke", s.mailboxAction(toAgents, func(r *http.Request) error {
		return s.box.RevokeKey(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/connections/{id}/revoke", s.mailboxAction(toAgents, func(r *http.Request) error {
		return s.box.RevokeConnection(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/starts", s.handleStartSet)
	mux.HandleFunc("POST /ui/mailbox/starts/remove", s.mailboxAction(toAgents, func(r *http.Request) error {
		return s.box.RemoveStart(r.Context(), r.PostFormValue("agent"))
	}))
	for path, allowed := range map[string]bool{"allow": true, "remove": false} {
		mux.HandleFunc("POST /ui/mailbox/hosts/"+path, s.mailboxAction(toAgents, func(r *http.Request) error {
			return s.box.SetCallbackHost(r.Context(), r.PostFormValue("agent"), r.PostFormValue("host"), allowed)
		}))
	}
	mux.HandleFunc("POST /ui/mailbox/stop", s.mailboxAction(toAgents, func(r *http.Request) error {
		return s.box.SetStopped(r.Context(), true)
	}))
	mux.HandleFunc("POST /ui/mailbox/resume", s.mailboxAction(func(*http.Request) string { return mailboxPath }, func(r *http.Request) error {
		return s.box.SetStopped(r.Context(), false)
	}))
}

func toAgents(*http.Request) string { return agentsPath }

func letterPath(r *http.Request) string { return "/ui/mailbox/letters/" + r.PathValue("id") }

// mailboxAction is a button that ends on a page again.
func (s *Server) mailboxAction(then func(*http.Request) string, do func(*http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.authorizePost(w, r); !ok {
			return
		}
		err := do(r)
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			uiError(w, err)
			return
		}
		http.Redirect(w, r, then(r), http.StatusSeeOther)
	}
}

// initial and tint make the round mark of an agent.
func initial(name string) string {
	r, _ := utf8.DecodeRuneInString(name)
	return strings.ToUpper(string(r))
}

func tint(name string) int {
	if name == mailbox.Claude {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return 1 + int(h.Sum32()%5)
}

// --- the letters ---

// status says in words what happens to a letter next, and in which color.
func status(l store.MailboxLetter) (text, tone string) {
	switch {
	case l.Asks():
		return l.Sender + " の答え待ち", "blocked"
	case l.State == "waiting":
		return l.Recipient + " の受け取り待ち", "waiting"
	case l.State == "received" && l.Kind == "request":
		return l.Recipient + " が作業中", "running"
	case l.State == "received":
		return l.Recipient + " が読んだ", "closed"
	case l.State == "expired":
		return "期限切れ", "failed"
	case l.State == "cancelled":
		return "取り消し", "closed"
	case l.ReplyOutcome == "failed":
		return "失敗", "failed"
	case l.ReplyOutcome == "cannot":
		return "できない", "failed"
	}
	return "返事あり", "done"
}

// said is one thing that somebody wrote.
type said struct {
	By, Label, Tone, Body string
	At                    time.Time
	Note                  string // who has read it
	NoteAt                time.Time
}

type letterView struct {
	store.MailboxLetter
	Status, Tone string
	Said         []said
}

func viewLetter(l store.MailboxLetter) letterView {
	v := letterView{MailboxLetter: l}
	v.Status, v.Tone = status(l)
	first := said{By: l.Sender, Label: letterKinds[l.Kind], Body: l.Body, At: l.CreatedAt}
	if !l.ReceivedAt.IsZero() {
		first.Note, first.NoteAt = l.Recipient+" が受け取り", l.ReceivedAt
	}
	v.Said = append(v.Said, first)
	for _, m := range l.Messages {
		e := said{By: m.Author, Label: messageKinds[m.Kind], Body: m.Body, At: m.At}
		if m.Kind == "question" {
			e.Tone = "blocked"
		}
		v.Said = append(v.Said, e)
	}
	if l.State == "replied" {
		e := said{By: l.Recipient, Label: "返事: " + cmp.Or(replyOutcomes[l.ReplyOutcome], l.ReplyOutcome), Tone: v.Tone, Body: l.ReplyBody, At: l.RepliedAt}
		if e.Note = l.Sender + " はまだ読んでいません"; !l.ReplyReadAt.IsZero() {
			e.Note, e.NoteAt = l.Sender+" が読んだ", l.ReplyReadAt
		}
		v.Said = append(v.Said, e)
	}
	return v
}

// thread is a line of the list: the letters that belong together, as the newest one stands.
type thread struct {
	letterView
	Last     said
	Snippet  string
	Selected bool
}

type threadView struct {
	ID      string
	Subject string
	Between []string
	Letters []letterView
	Last    time.Time
}

type mailboxView struct {
	StoppedAt time.Time
	Agents    []agentView
	Asking    int // agents that wait for a permission
	Threads   []thread
	More      bool
	Open      *threadView
	Chosen    bool // the human asked for this one. Otherwise it is the newest, for a wide screen.
}

func snippet(body string) string {
	line := []rune(strings.Join(strings.Fields(body), " "))
	if len(line) > snippetRunes {
		return string(line[:snippetRunes]) + "…"
	}
	return string(line)
}

func (s *Server) threads(ctx context.Context) (out []thread, more bool, err error) {
	letters, err := s.box.Letters(ctx, mailboxListSize+1)
	if err != nil {
		return nil, false, err
	}
	if len(letters) > mailboxListSize {
		letters, more = letters[:mailboxListSize], true
	}
	known := make(map[string]bool)
	for _, l := range letters { // newest first
		if known[l.ConversationID] {
			continue
		}
		known[l.ConversationID] = true
		if l.State == "received" && l.Kind == "request" { // only here the notes in between matter
			if l, err = s.box.Letter(ctx, l.LetterID); errors.Is(err, store.ErrNotFound) {
				continue
			} else if err != nil {
				return nil, false, err
			}
		}
		t := thread{letterView: viewLetter(l)}
		t.Last = t.Said[len(t.Said)-1]
		t.Snippet = snippet(t.Last.Body)
		out = append(out, t)
	}
	slices.SortStableFunc(out, func(a, b thread) int { return b.Last.At.Compare(a.Last.At) })
	return out, more, nil
}

func (s *Server) openThread(ctx context.Context, conversation string) (*threadView, error) {
	letters, err := s.box.Conversation(ctx, conversation)
	if err != nil {
		return nil, err
	}
	if len(letters) == 0 {
		return nil, store.ErrNotFound
	}
	v := &threadView{ID: conversation, Subject: letters[0].Subject, Between: []string{letters[0].Sender, letters[0].Recipient}}
	for _, l := range letters {
		lv := viewLetter(l)
		v.Letters = append(v.Letters, lv)
		if at := lv.Said[len(lv.Said)-1].At; at.After(v.Last) {
			v.Last = at
		}
	}
	return v, nil
}

// renderMailbox shows the list and one conversation: that of the given letter, or the newest.
func (s *Server) renderMailbox(w http.ResponseWriter, r *http.Request, sess store.UISession, letterID string) {
	ctx := r.Context()
	fail := func(err error) {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		uiError(w, err)
	}
	v := mailboxView{Chosen: letterID != ""}
	var conversation string
	if v.Chosen {
		l, err := s.box.Letter(ctx, letterID)
		if err != nil {
			fail(err)
			return
		}
		conversation = l.ConversationID
	}
	var err error
	if v.Threads, v.More, err = s.threads(ctx); err != nil {
		fail(err)
		return
	}
	if !v.Chosen && len(v.Threads) > 0 {
		conversation = v.Threads[0].ConversationID
	}
	if conversation != "" {
		if v.Open, err = s.openThread(ctx, conversation); err != nil {
			fail(err)
			return
		}
	}
	for i := range v.Threads {
		v.Threads[i].Selected = v.Threads[i].ConversationID == conversation
	}
	if v.StoppedAt, err = s.box.StoppedAt(ctx); err != nil {
		fail(err)
		return
	}
	if v.Agents, err = s.agents(ctx); err != nil {
		fail(err)
		return
	}
	for _, a := range v.Agents {
		for _, h := range a.Hosts {
			if !h.Allowed {
				v.Asking++
			}
		}
	}
	renderPage(w, sess, http.StatusOK, "mailbox", page{Title: "受信箱", View: v, Mail: true})
}

// --- the agents and their access ---

type hostView struct {
	store.MailboxCallbackHost
	Subscriptions []store.MailboxSubscription
}

type agentView struct {
	Name        string
	Title       string
	Own         bool // Claude, which needs neither a key nor a login here
	Key         *store.MailboxAgentKey
	Connections []store.MailboxConnection // made by an OAuth login
	LastSeen    time.Time
	Start       *mailbox.Start // the gateway calls its URL
	Hosts       []hostView     // where it wants its news by MCP Events
}

// Access reports whether the agent can use the mailbox at all.
func (a agentView) Access() bool { return a.Own || a.Key != nil || len(a.Connections) > 0 }

// Dot is the color of the agent: in use, ready but not seen since the start, or without access.
func (a agentView) Dot() string {
	switch {
	case !a.Access():
		return "off"
	case a.LastSeen.IsZero():
		return "ready"
	}
	return "on"
}

type agentsView struct {
	StoppedAt     time.Time
	Agents        []agentView
	Wakes         []store.MailboxWake
	Issuer, Error string
	NewAgent      string
	NewKey        string // in this response only
	Registered    bool   // some agent has a start URL
	StartAgent    string // what was typed into a form that was refused; never the URL or the token
	StartError    string
}

// agents lists everyone who can have letters, Claude first.
func (s *Server) agents(ctx context.Context) ([]agentView, error) {
	keys, err := s.box.Keys(ctx)
	if err != nil {
		return nil, err
	}
	conns, err := s.box.Connections(ctx)
	if err != nil {
		return nil, err
	}
	hosts, err := s.box.CallbackHosts(ctx)
	if err != nil {
		return nil, err
	}
	subs, err := s.box.Subscriptions(ctx)
	if err != nil {
		return nil, err
	}
	starts, err := s.box.Starts(ctx)
	if err != nil {
		return nil, err
	}
	out := []agentView{{Name: mailbox.Claude, Title: "この gateway につながっている Claude", Own: true, LastSeen: s.box.LastSeen(mailbox.Claude)}}
	for _, p := range s.box.Peers() {
		a := agentView{Name: p.Name, Title: p.Title, LastSeen: s.box.LastSeen(p.Name)}
		for i := range keys {
			if keys[i].Agent == a.Name {
				a.Key = &keys[i]
			}
		}
		for _, c := range conns {
			if c.Agent == a.Name {
				a.Connections = append(a.Connections, c)
			}
		}
		for i := range starts {
			if starts[i].Agent == a.Name {
				a.Start = &starts[i]
			}
		}
		for _, h := range hosts {
			if h.Agent != a.Name {
				continue
			}
			hv := hostView{MailboxCallbackHost: h}
			for _, b := range subs {
				if b.Agent == h.Agent && mailbox.CallbackHost(b.URL) == h.Host {
					hv.Subscriptions = append(hv.Subscriptions, b)
				}
			}
			a.Hosts = append(a.Hosts, hv)
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Server) renderAgents(w http.ResponseWriter, r *http.Request, sess store.UISession, status int, v agentsView) {
	ctx := r.Context()
	var err error
	if v.StoppedAt, err = s.box.StoppedAt(ctx); err != nil {
		uiError(w, err)
		return
	}
	if v.Agents, err = s.agents(ctx); err != nil {
		uiError(w, err)
		return
	}
	v.Registered = slices.ContainsFunc(v.Agents, func(a agentView) bool { return a.Start != nil })
	if v.Wakes, err = s.box.Wakes(ctx, wakeListSize); err != nil {
		uiError(w, err)
		return
	}
	v.Issuer = s.issuer
	renderPage(w, sess, status, "mailbox-agents", page{Title: "受信箱の相手と設定", View: v, Mail: true, Src: agentsPath})
}

func (s *Server) handleAgentKeyIssue(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	v := agentsView{NewAgent: r.PostFormValue("agent")}
	key, err := s.box.IssueKey(r.Context(), v.NewAgent)
	status := http.StatusOK
	switch {
	case err == nil:
		v.NewKey = key
	case errors.Is(err, mailbox.ErrUnknownPeer):
		status, v.Error = http.StatusBadRequest, err.Error()
	case errors.Is(err, store.ErrMailboxAgentKeyTaken):
		status, v.Error = http.StatusConflict, "鍵は発行済みです。発行し直すときは、先に今の鍵を止めてください"
	default:
		uiError(w, err)
		return
	}
	s.renderAgents(w, r, sess, status, v)
}

// handleStartSet registers or replaces a start URL. Neither the URL nor the token is ever sent back.
func (s *Server) handleStartSet(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	agent := r.PostFormValue("agent")
	err := s.box.SetStart(r.Context(), agent, r.PostFormValue("url"), r.PostFormValue("token"))
	var wrong mailbox.StartError
	switch {
	case err == nil:
		http.Redirect(w, r, agentsPath, http.StatusSeeOther)
	case errors.As(err, &wrong):
		s.renderAgents(w, r, sess, http.StatusBadRequest, agentsView{StartAgent: agent, StartError: wrong.Error()})
	default:
		uiError(w, err)
	}
}
