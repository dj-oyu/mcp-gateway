package webui

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	mailboxListSize = 100
	wakeListSize    = 20
	snippetRunes    = 90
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
	mux.HandleFunc("GET "+mailboxScriptPath, s.handleMailboxScript)
	s.registerBoardRoutes(mux)
	s.mailboxPage(mux, "", func(r *http.Request) (any, error) { return s.inbox(r.Context(), "") })
	s.mailboxPage(mux, "/letters/{id}", func(r *http.Request) (any, error) { return s.inbox(r.Context(), r.PathValue("id")) })
	s.mailboxPage(mux, "/agents", func(r *http.Request) (any, error) { return s.agentsPage(r.Context()) })

	mux.HandleFunc("POST /ui/mailbox/letters/{id}/cancel", s.mailboxAction(func(r *http.Request) error {
		return s.box.Cancel(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/keys", s.handleAgentKeyIssue)
	mux.HandleFunc("POST /ui/mailbox/keys/{id}/revoke", s.mailboxAction(func(r *http.Request) error {
		return s.box.RevokeKey(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/connections/{id}/revoke", s.mailboxAction(func(r *http.Request) error {
		return s.box.RevokeConnection(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/agents/add", s.mailboxAction(func(r *http.Request) error {
		return s.box.AddAgent(r.Context(), r.PostFormValue("agent"), r.PostFormValue("title"))
	}))
	mux.HandleFunc("POST /ui/mailbox/agents/title", s.mailboxAction(func(r *http.Request) error {
		return s.box.SetTitle(r.Context(), r.PostFormValue("agent"), r.PostFormValue("title"))
	}))
	mux.HandleFunc("POST /ui/mailbox/agents/remove", s.mailboxAction(func(r *http.Request) error {
		return s.box.RemoveAgent(r.Context(), r.PostFormValue("agent"))
	}))
	// Neither the URL nor the token is ever sent back.
	mux.HandleFunc("POST /ui/mailbox/starts", s.mailboxAction(func(r *http.Request) error {
		return s.box.SetStart(r.Context(), r.PostFormValue("agent"), r.PostFormValue("url"), r.PostFormValue("token"))
	}))
	mux.HandleFunc("POST /ui/mailbox/starts/remove", s.mailboxAction(func(r *http.Request) error {
		return s.box.RemoveStart(r.Context(), r.PostFormValue("agent"))
	}))
	for path, allowed := range map[string]bool{"allow": true, "remove": false} {
		mux.HandleFunc("POST /ui/mailbox/hosts/"+path, s.mailboxAction(func(r *http.Request) error {
			return s.box.SetCallbackHost(r.Context(), r.PostFormValue("agent"), r.PostFormValue("host"), allowed)
		}))
	}
	for path, stopped := range map[string]bool{"stop": true, "resume": false} {
		mux.HandleFunc("POST /ui/mailbox/"+path, s.mailboxAction(func(r *http.Request) error {
			return s.box.SetStopped(r.Context(), stopped)
		}))
	}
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
	By     string `json:"by"`
	Label  string `json:"label"`
	Tone   string `json:"tone,omitempty"`
	Body   string `json:"body"`
	At     string `json:"at"`
	Note   string `json:"note,omitempty"` // who has read it
	NoteAt string `json:"noteAt,omitempty"`
}

type letterView struct {
	ID           string `json:"id"`
	Conversation string `json:"conversation"`
	Subject      string `json:"subject"`
	Status       string `json:"status"`
	Tone         string `json:"tone"`
	Open         bool   `json:"open"` // it can still be cancelled
	CreatedAt    string `json:"createdAt"`
	ExpiresAt    string `json:"expiresAt"`
	Returns      int    `json:"returns"`
	Hop          int    `json:"hop"`
	Said         []said `json:"said"`
}

func viewLetter(l store.MailboxLetter) letterView {
	v := letterView{ID: l.LetterID, Conversation: l.ConversationID, Subject: l.Subject, Open: l.Open(),
		CreatedAt: iso(l.CreatedAt), ExpiresAt: iso(l.ExpiresAt), Returns: l.Returns, Hop: l.Hop}
	v.Status, v.Tone = status(l)
	first := said{By: l.Sender, Label: letterKinds[l.Kind], Body: l.Body, At: iso(l.CreatedAt)}
	if !l.ReceivedAt.IsZero() {
		first.Note, first.NoteAt = l.Recipient+" が受け取り", iso(l.ReceivedAt)
	}
	v.Said = append(v.Said, first)
	for _, m := range l.Messages {
		e := said{By: m.Author, Label: messageKinds[m.Kind], Body: m.Body, At: iso(m.At)}
		if m.Kind == "question" {
			e.Tone = "blocked"
		}
		v.Said = append(v.Said, e)
	}
	if l.State == "replied" {
		e := said{By: l.Recipient, Label: "返事: " + cmp.Or(replyOutcomes[l.ReplyOutcome], l.ReplyOutcome), Tone: v.Tone, Body: l.ReplyBody, At: iso(l.RepliedAt)}
		if e.Note = l.Sender + " はまだ読んでいません"; !l.ReplyReadAt.IsZero() {
			e.Note, e.NoteAt = l.Sender+" が読んだ", iso(l.ReplyReadAt)
		}
		v.Said = append(v.Said, e)
	}
	return v
}

func (l letterView) last() said { return l.Said[len(l.Said)-1] }

// threadRow is a line of the list: the letters that belong together, as the newest one stands.
type threadRow struct {
	ID      string `json:"id"` // of the conversation
	Letter  string `json:"letter"`
	From    string `json:"from"`
	To      string `json:"to"`
	Subject string `json:"subject"`
	By      string `json:"by"`
	Snippet string `json:"snippet"`
	At      string `json:"at"`
	Status  string `json:"status"`
	Tone    string `json:"tone"`
}

type threadView struct {
	ID      string       `json:"id"`
	Subject string       `json:"subject"`
	Between []string     `json:"between"`
	Letters []letterView `json:"letters"`
	Last    string       `json:"last"`
}

type agentDot struct {
	Name string `json:"name"`
	Dot  string `json:"dot"`
}

type inboxView struct {
	StoppedAt string      `json:"stoppedAt"`
	Agents    []agentDot  `json:"agents"`
	Asking    int         `json:"asking"` // hosts that wait for a permission
	Threads   []threadRow `json:"threads"`
	More      bool        `json:"more"`
	Open      *threadView `json:"open"` // that of the given letter, or else the newest
}

func snippet(body string) string {
	line := []rune(strings.Join(strings.Fields(body), " "))
	if len(line) > snippetRunes {
		return string(line[:snippetRunes]) + "…"
	}
	return string(line)
}

func (s *Server) threads(ctx context.Context) (out []threadRow, more bool, err error) {
	letters, err := s.box.Letters(ctx, mailboxListSize+1)
	if err != nil {
		return nil, false, err
	}
	if len(letters) > mailboxListSize {
		letters, more = letters[:mailboxListSize], true
	}
	known := make(map[string]bool)
	out = []threadRow{}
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
		v := viewLetter(l)
		last := v.last()
		out = append(out, threadRow{ID: v.Conversation, Letter: v.ID, From: l.Sender, To: l.Recipient, Subject: v.Subject,
			By: last.By, Snippet: snippet(last.Body), At: last.At, Status: v.Status, Tone: v.Tone})
	}
	slices.SortStableFunc(out, func(a, b threadRow) int { return cmp.Compare(b.At, a.At) })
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
		v.Last = max(v.Last, lv.last().At)
	}
	return v, nil
}

// inbox is the list and one conversation. With a letter that does not exist it is the list alone,
// together with ErrNotFound.
func (s *Server) inbox(ctx context.Context, letterID string) (any, error) {
	var v inboxView
	var err error
	if v.Threads, v.More, err = s.threads(ctx); err != nil {
		return nil, err
	}
	var conversation string
	var missing error
	if letterID != "" {
		l, err := s.box.Letter(ctx, letterID)
		if missing = err; err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		conversation = l.ConversationID
	} else if len(v.Threads) > 0 {
		conversation = v.Threads[0].ID
	}
	if conversation != "" {
		if v.Open, err = s.openThread(ctx, conversation); err != nil {
			return nil, err
		}
	}
	at, err := s.box.StoppedAt(ctx)
	if err != nil {
		return nil, err
	}
	v.StoppedAt = iso(at)
	agents, err := s.agents(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		v.Agents = append(v.Agents, agentDot{a.Name, a.Dot})
		for _, h := range a.Hosts {
			if !h.Allowed {
				v.Asking++
			}
		}
	}
	return v, missing
}

// --- the agents and their access ---

// The views name what the screen shows, field by field. Callback addresses, secrets and hashes are
// in the structs of the store and must not get here.

type subscriptionView struct {
	Name        string `json:"name"`
	ExpiresAt   string `json:"expiresAt"`
	DeliveredAt string `json:"deliveredAt"`
	Failed      string `json:"failed"` // why the last try went wrong
}

type hostView struct {
	Host          string             `json:"host"`
	Allowed       bool               `json:"allowed"`
	Subscriptions []subscriptionView `json:"subscriptions"`
}

type keyView struct {
	ID        string `json:"id"`
	CreatedAt string `json:"createdAt"`
}

type connectionView struct {
	ID        string `json:"id"`
	Client    string `json:"client"`
	CreatedAt string `json:"createdAt"`
}

type startView struct {
	Host string `json:"host"`
}

type agentView struct {
	Name        string           `json:"name"`
	Title       string           `json:"title"`
	Own         bool             `json:"own"`   // Claude, which needs neither a key nor a login here
	Added       bool             `json:"added"` // by the human on a page, who may also rename and remove it
	Dot         string           `json:"dot"`   // in use, ready but not seen since the start, or without access
	Key         *keyView         `json:"key"`
	Connections []connectionView `json:"connections"` // made by an OAuth login
	LastSeen    string           `json:"lastSeen"`
	Start       *startView       `json:"start"` // the gateway calls its URL
	Hosts       []hostView       `json:"hosts"` // where it wants its news by MCP Events
}

type wakeView struct {
	Seq     int64  `json:"id"`
	Agent   string `json:"agent"`
	Way     string `json:"way"`
	Outcome string `json:"outcome"`
	Letter  string `json:"letter"`
	At      string `json:"at"`
}

type agentsView struct {
	StoppedAt string      `json:"stoppedAt"`
	Agents    []agentView `json:"agents"`
	Wakes     []wakeView  `json:"wakes"`
	Issuer    string      `json:"issuer"`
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
	out := []agentView{{Name: mailbox.Claude, Title: "この gateway につながっている Claude", Own: true, Dot: "on", LastSeen: iso(s.box.LastSeen(mailbox.Claude))}}
	if out[0].LastSeen == "" {
		out[0].Dot = "ready"
	}
	for _, p := range s.box.Peers() {
		a := agentView{Name: p.Name, Title: p.Title, Added: s.box.Added(p.Name), LastSeen: iso(s.box.LastSeen(p.Name))}
		for _, k := range keys {
			if k.Agent == a.Name {
				a.Key = &keyView{k.KeyID, iso(k.CreatedAt)}
			}
		}
		for _, c := range conns {
			if c.Agent == a.Name {
				a.Connections = append(a.Connections, connectionView{c.ID, c.ClientName, iso(c.CreatedAt)})
			}
		}
		for _, st := range starts {
			if st.Agent == a.Name {
				a.Start = &startView{st.Host}
			}
		}
		for _, h := range hosts {
			if h.Agent != a.Name {
				continue
			}
			hv := hostView{Host: h.Host, Allowed: h.Allowed}
			for _, b := range subs {
				if b.Agent == h.Agent && mailbox.CallbackHost(b.URL) == h.Host {
					sv := subscriptionView{Name: eventNames[b.Name], ExpiresAt: iso(b.ExpiresAt), DeliveredAt: iso(b.DeliveredAt)}
					if !b.FailedAt.IsZero() {
						sv.Failed = wakeOutcomes[b.LastError]
					}
					hv.Subscriptions = append(hv.Subscriptions, sv)
				}
			}
			a.Hosts = append(a.Hosts, hv)
		}
		switch {
		case a.Key == nil && len(a.Connections) == 0:
			a.Dot = "off"
		case a.LastSeen == "":
			a.Dot = "ready"
		default:
			a.Dot = "on"
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Server) agentsPage(ctx context.Context) (any, error) {
	v := agentsView{Issuer: s.issuer}
	at, err := s.box.StoppedAt(ctx)
	if err != nil {
		return nil, err
	}
	v.StoppedAt = iso(at)
	if v.Agents, err = s.agents(ctx); err != nil {
		return nil, err
	}
	wakes, err := s.box.Wakes(ctx, wakeListSize)
	if err != nil {
		return nil, err
	}
	for _, k := range wakes {
		v.Wakes = append(v.Wakes, wakeView{k.Seq, k.Agent, wakeWays[k.Via], wakeOutcomes[k.Outcome], k.LetterID, iso(k.At)})
	}
	return v, nil
}

// handleAgentKeyIssue is the only answer that ever holds a key.
func (s *Server) handleAgentKeyIssue(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authorizePost(w, r); !ok {
		return
	}
	agent := r.PostFormValue("agent")
	key, err := s.box.IssueKey(r.Context(), agent)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]string{"agent": agent, "key": key})
	case errors.Is(err, mailbox.ErrUnknownPeer):
		refuse(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrMailboxAgentKeyTaken):
		refuse(w, http.StatusConflict, "鍵は発行済みです。発行し直すときは、先に今の鍵を止めてください")
	default:
		uiError(w, err)
	}
}
