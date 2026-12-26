package webui

import (
	"errors"
	"net/http"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const mailboxListSize = 100

var letterStates = map[string]string{
	"waiting": "待ち", "received": "受け取り済み", "replied": "返事あり", "expired": "期限切れ", "cancelled": "取り消し",
}

var letterKinds = map[string]string{"request": "依頼", "notice": "お知らせ"}

var replyOutcomes = map[string]string{"done": "できた", "cannot": "できない", "failed": "試したが失敗した", "needs_human": "あなたの判断が必要"}

var messageKinds = map[string]string{"progress": "途中経過", "question": "質問", "answer": "質問への答え"}

func (s *Server) registerMailboxRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui/mailbox", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		s.renderMailbox(w, r, sess, http.StatusOK, mailboxView{})
	}))
	mux.HandleFunc("GET /ui/mailbox/letters/{id}", s.signedIn(s.handleLetter))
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
	mux.HandleFunc("POST /ui/mailbox/stop", s.mailboxAction(func(r *http.Request) error {
		return s.box.SetStopped(r.Context(), true)
	}))
	mux.HandleFunc("POST /ui/mailbox/resume", s.mailboxAction(func(r *http.Request) error {
		return s.box.SetStopped(r.Context(), false)
	}))
}

// mailboxAction is a button that ends on the list again.
func (s *Server) mailboxAction(do func(*http.Request) error) http.HandlerFunc {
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
		http.Redirect(w, r, "/ui/mailbox", http.StatusSeeOther)
	}
}

type agentView struct {
	Name        string
	Title       string
	Key         *store.MailboxAgentKey
	Connections []store.MailboxConnection // made by an OAuth login; with no key and none of these, no access
	LastSeen    time.Time
}

type mailboxView struct {
	StoppedAt      time.Time
	Agents         []agentView
	ClaudeSeen     time.Time
	Letters        []store.MailboxLetter
	NewAgent       string
	NewKey         string // in this response only
	Issuer, Error  string
	LettersAreMore bool
}

func (s *Server) renderMailbox(w http.ResponseWriter, r *http.Request, sess store.UISession, status int, v mailboxView) {
	ctx := r.Context()
	var err error
	if v.StoppedAt, err = s.box.StoppedAt(ctx); err != nil {
		uiError(w, err)
		return
	}
	keys, err := s.box.Keys(ctx)
	if err != nil {
		uiError(w, err)
		return
	}
	conns, err := s.box.Connections(ctx)
	if err != nil {
		uiError(w, err)
		return
	}
	for _, p := range s.box.Peers() {
		name := p.Name
		a := agentView{Name: name, Title: p.Title, LastSeen: s.box.LastSeen(name)}
		for i := range keys {
			if keys[i].Agent == name {
				a.Key = &keys[i]
			}
		}
		for _, c := range conns {
			if c.Agent == name {
				a.Connections = append(a.Connections, c)
			}
		}
		v.Agents = append(v.Agents, a)
	}
	v.ClaudeSeen = s.box.LastSeen(mailbox.Claude)
	if v.Letters, err = s.box.Letters(ctx, mailboxListSize+1); err != nil {
		uiError(w, err)
		return
	}
	if len(v.Letters) > mailboxListSize {
		v.Letters, v.LettersAreMore = v.Letters[:mailboxListSize], true
	}
	v.Issuer = s.issuer
	render(w, sess, status, "mailbox", "受信箱", v)
}

func (s *Server) handleAgentKeyIssue(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	v := mailboxView{NewAgent: r.PostFormValue("agent")}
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
	s.renderMailbox(w, r, sess, status, v)
}

func (s *Server) handleLetter(w http.ResponseWriter, r *http.Request, sess store.UISession) {
	l, err := s.box.Letter(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		uiError(w, err)
		return
	}
	render(w, sess, http.StatusOK, "letter", "手紙", l)
}
