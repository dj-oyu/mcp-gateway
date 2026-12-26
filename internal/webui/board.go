package webui

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	boardPath     = "/ui/mailbox/board"
	boardListSize = 50
)

// The bulletin board. Only these pages can delete a post, correct one or pin an announcement.
func (s *Server) registerBoardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+boardPath, s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		s.renderBoard(w, r, sess, http.StatusOK, boardView{Query: r.URL.Query().Get("q")})
	}))
	mux.HandleFunc("GET /ui/mailbox/board/{id}", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess store.UISession) {
		version, _ := strconv.Atoi(r.URL.Query().Get("version"))
		s.renderPost(w, r, sess, http.StatusOK, max(0, version), postView{})
	}))
	toBoard := func(*http.Request) string { return boardPath }
	mux.HandleFunc("POST /ui/mailbox/board/{id}/delete", s.mailboxAction(toBoard, func(r *http.Request) error {
		return s.box.DeletePost(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/board/{id}/correction", s.handleCorrection)
	mux.HandleFunc("POST /ui/mailbox/board/{id}/correction/delete", s.mailboxAction(postPath, func(r *http.Request) error {
		return s.box.RemoveCorrection(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/announcements", s.handleAnnounce)
	mux.HandleFunc("POST /ui/mailbox/announcements/{id}/delete", s.mailboxAction(toBoard, func(r *http.Request) error {
		return s.box.RemoveAnnouncement(r.Context(), r.PathValue("id"))
	}))
}

func postPath(r *http.Request) string { return boardPath + "/" + r.PathValue("id") }

// announcement says which of the agents have it.
type announcement struct {
	store.Announcement
	Read, Given, Not []string
}

type boardView struct {
	Announcements []announcement
	Posts         []store.Post
	Total         int
	Query         string
	Error, Typed  string // a form that was refused
	Max           int
}

type postView struct {
	Post         store.Post
	Error, Typed string
	Max          int
}

func (s *Server) renderBoard(w http.ResponseWriter, r *http.Request, sess store.UISession, status int, v boardView) {
	ctx := r.Context()
	pinned, err := s.box.Announcements(ctx)
	if err != nil {
		uiError(w, err)
		return
	}
	agents := []string{mailbox.Claude}
	for _, p := range s.box.Peers() {
		agents = append(agents, p.Name)
	}
	for _, a := range pinned {
		av := announcement{Announcement: a}
		got := make(map[string]store.AnnouncementShown)
		for _, seen := range a.Seen {
			got[seen.Agent] = seen
		}
		for _, name := range agents {
			switch seen, ok := got[name]; {
			case !ok:
				av.Not = append(av.Not, name)
			case seen.Confirmed:
				av.Read = append(av.Read, name)
			default:
				av.Given = append(av.Given, name)
			}
		}
		v.Announcements = append(v.Announcements, av)
	}
	if v.Posts, v.Total, err = s.box.Posts(ctx, v.Query, boardListSize); err != nil {
		uiError(w, err)
		return
	}
	v.Max = mailbox.MaxHumanRunes
	p := page{Title: "掲示板", View: v, Mail: true}
	if r.Method == http.MethodPost {
		p.Src = boardPath
	}
	renderPage(w, sess, status, "mailbox-board", p)
}

func (s *Server) renderPost(w http.ResponseWriter, r *http.Request, sess store.UISession, status, version int, v postView) {
	var err error
	v.Post, err = s.box.Post(r.Context(), r.PathValue("id"), version)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		uiError(w, err)
		return
	}
	if v.Error == "" && v.Post.Correction != nil {
		v.Typed = v.Post.Correction.Body
	}
	v.Max = mailbox.MaxHumanRunes
	p := page{Title: "掲示板", View: v, Mail: true}
	if r.Method == http.MethodPost {
		p.Src = postPath(r)
	}
	renderPage(w, sess, status, "mailbox-post", p)
}

func (s *Server) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	body := r.PostFormValue("body")
	switch err := s.box.Announce(r.Context(), body); {
	case err == nil:
		http.Redirect(w, r, boardPath, http.StatusSeeOther)
	case errors.Is(err, mailbox.ErrHumanText), errors.Is(err, mailbox.ErrTooManyAnnouncements):
		s.renderBoard(w, r, sess, http.StatusBadRequest, boardView{Error: err.Error(), Typed: body})
	default:
		uiError(w, err)
	}
}

func (s *Server) handleCorrection(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	body := r.PostFormValue("body")
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	switch err := s.box.CorrectPost(r.Context(), r.PathValue("id"), version, body); {
	case err == nil:
		http.Redirect(w, r, postPath(r), http.StatusSeeOther)
	case errors.Is(err, mailbox.ErrHumanText):
		s.renderPost(w, r, sess, http.StatusBadRequest, 0, postView{Error: err.Error(), Typed: body})
	case errors.Is(err, store.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		uiError(w, err)
	}
}
