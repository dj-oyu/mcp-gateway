package webui

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/setup"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

type setupView struct {
	Problem, Error string
	Name, System   string
	SystemName     string
	Command        string // in this response only
	CodeUntil      time.Time
}

func (s *Server) renderSetup(w http.ResponseWriter, sess store.UISession, status int, v setupView) {
	v.Problem = s.setup.Problem()
	render(w, sess, status, "setup", "導入", v)
}

// handleSetup makes a one-time code and hands it out in a script or in a command line.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorizePost(w, r)
	if !ok {
		return
	}
	v := setupView{Name: strings.TrimSpace(r.PostFormValue("name")), System: r.PostFormValue("system")}
	if s.setup.Problem() != "" {
		s.renderSetup(w, sess, http.StatusServiceUnavailable, v)
		return
	}
	// Checked before a code exists, so that a typo does not leave one behind.
	if _, _, err := s.setup.Script(v.System, "", v.Name); errors.Is(err, setup.ErrName) {
		v.Error = err.Error()
		s.renderSetup(w, sess, http.StatusBadRequest, v)
		return
	} else if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code, until := s.setup.NewCode()
	if r.PostFormValue("how") == "command" {
		v.Command, v.CodeUntil = s.setup.Command(v.System, code, v.Name), until
		v.SystemName = map[string]string{"windows": "Windows", "linux": "Linux "}[v.System]
		s.renderSetup(w, sess, http.StatusOK, v)
		return
	}
	body, name, err := s.setup.Script(v.System, code, v.Name)
	if err != nil {
		uiError(w, err)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	_, _ = w.Write(body)
}
