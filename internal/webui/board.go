package webui

import (
	"context"
	"net/http"
	"strconv"

	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const boardListSize = 50

// The bulletin board. Only these pages can delete a post, correct one or pin an announcement.
func (s *Server) registerBoardRoutes(mux *http.ServeMux) {
	s.mailboxPage(mux, "/board", func(r *http.Request) (any, error) { return s.board(r.Context(), r.URL.Query().Get("q")) })
	s.mailboxPage(mux, "/board/{id}", func(r *http.Request) (any, error) {
		version, _ := strconv.Atoi(r.URL.Query().Get("version"))
		return s.post(r.Context(), r.PathValue("id"), max(0, version))
	})
	mux.HandleFunc("POST /ui/mailbox/board/{id}/delete", s.mailboxAction(func(r *http.Request) error {
		return s.box.DeletePost(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/board/{id}/correction", s.mailboxAction(func(r *http.Request) error {
		version, _ := strconv.Atoi(r.PostFormValue("version"))
		return s.box.CorrectPost(r.Context(), r.PathValue("id"), version, r.PostFormValue("body"))
	}))
	mux.HandleFunc("POST /ui/mailbox/board/{id}/correction/delete", s.mailboxAction(func(r *http.Request) error {
		return s.box.RemoveCorrection(r.Context(), r.PathValue("id"))
	}))
	mux.HandleFunc("POST /ui/mailbox/announcements", s.mailboxAction(func(r *http.Request) error {
		return s.box.Announce(r.Context(), r.PostFormValue("body"))
	}))
	mux.HandleFunc("POST /ui/mailbox/announcements/{id}/delete", s.mailboxAction(func(r *http.Request) error {
		return s.box.RemoveAnnouncement(r.Context(), r.PathValue("id"))
	}))
}

// announcementView says which of the agents have it.
type announcementView struct {
	ID    string   `json:"id"`
	Body  string   `json:"body"`
	At    string   `json:"at"`
	Read  []string `json:"read"`
	Given []string `json:"given"`
	Not   []string `json:"not"`
}

type postRow struct {
	ID         string `json:"id"`
	Author     string `json:"author"`
	Title      string `json:"title"`
	Start      string `json:"start"`      // of the text, in Markdown
	Correction string `json:"correction"` // the start of it
	Version    int    `json:"version"`
	At         string `json:"at"`
}

type boardView struct {
	Announcements []announcementView `json:"announcements"`
	Posts         []postRow          `json:"posts"`
	Total         int                `json:"total"`
	Max           int                `json:"max"`
}

type correctionView struct {
	About int    `json:"about"`
	Body  string `json:"body"`
	At    string `json:"at"`
}

type versionView struct {
	Version int    `json:"id"`
	Author  string `json:"author"`
	At      string `json:"at"`
	Kept    bool   `json:"kept"`
}

type postView struct {
	ID         string          `json:"id"`
	Version    int             `json:"version"`
	Current    int             `json:"current"`
	Author     string          `json:"author"`
	Title      string          `json:"title"`
	Body       string          `json:"body"`
	Kept       bool            `json:"kept"` // false: the text of this version is gone
	At         string          `json:"at"`
	Correction *correctionView `json:"correction"`
	History    []versionView   `json:"history"`
	Max        int             `json:"max"`
}

// start is enough of a text for one line of the list, once the script has taken the marks out.
func start(body string) string {
	if text := []rune(body); len(text) > 300 {
		return string(text[:300])
	}
	return body
}

func (s *Server) board(ctx context.Context, query string) (any, error) {
	v := boardView{Max: mailbox.MaxHumanRunes}
	pinned, err := s.box.Announcements(ctx)
	if err != nil {
		return nil, err
	}
	agents := []string{mailbox.Claude}
	for _, p := range s.box.Peers() {
		agents = append(agents, p.Name)
	}
	for _, a := range pinned {
		av := announcementView{ID: a.ID, Body: a.Body, At: iso(a.At)}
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
	posts, total, err := s.box.Posts(ctx, query, boardListSize)
	if err != nil {
		return nil, err
	}
	v.Total = total
	for _, p := range posts {
		row := postRow{ID: p.PostID, Author: p.Author, Title: p.Title, Start: start(p.Body), Version: p.Current, At: iso(p.At)}
		if p.Correction != nil {
			row.Correction = start(p.Correction.Body)
		}
		v.Posts = append(v.Posts, row)
	}
	return v, nil
}

func (s *Server) post(ctx context.Context, id string, version int) (any, error) {
	p, err := s.box.Post(ctx, id, version)
	if err != nil {
		return nil, err
	}
	v := postView{ID: p.PostID, Version: p.Version, Current: p.Current, Author: p.Author, Title: p.Title, Body: p.Body, Kept: p.Kept, At: iso(p.At), Max: mailbox.MaxHumanRunes}
	if c := p.Correction; c != nil {
		v.Correction = &correctionView{c.AboutVersion, c.Body, iso(c.At)}
	}
	for _, h := range p.History {
		v.History = append(v.History, versionView{h.Version, h.Author, iso(h.At), h.Kept})
	}
	return v, nil
}
