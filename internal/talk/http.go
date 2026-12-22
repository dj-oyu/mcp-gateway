package talk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed ui
var ui embed.FS

// uiVersion names the page as a whole. A page that stays open learns from it that it is out of date.
var uiVersion = func() string {
	h := sha256.New()
	for _, name := range []string{"index.html", "app.js", "markdown.js", "app.css", "wave.svg", "crest.svg"} {
		h.Write(uiFile(name))
	}
	return hex.EncodeToString(h.Sum(nil)[:6])
}()

func uiFile(name string) []byte {
	body, err := ui.ReadFile("ui/" + name)
	if err != nil {
		panic(err) // embedded at build time
	}
	return body
}

const (
	maxAnswer = 16 << 20
	maxImage  = 10 << 20
)

var (
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`) // machines and apps
	itemRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	convRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

	errWait     = fail(http.StatusTooManyRequests, "間違いが続いたため、1 分待ってください")
	errNotKnown = fail(http.StatusUnauthorized, "この機器は登録されていません")

	ok = map[string]bool{"ok": true}
)

type failure struct {
	status int
	why    string
}

func (f failure) Error() string { return f.why }

func fail(status int, why string) error { return failure{status, why} }

func statusOf(err error) int {
	var f failure
	switch {
	case errors.As(err, &f):
		return f.status
	case errors.Is(err, errSession):
		return http.StatusUnauthorized
	case errors.Is(err, errStale):
		return http.StatusPreconditionRequired // the page asks for the passkey and tries again
	case errors.Is(err, errPasskey), errors.Is(err, errCode):
		return http.StatusForbidden
	case errors.Is(err, errUnknown):
		return http.StatusNotFound
	case errors.Is(err, errOffline), errors.Is(err, errBusy):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func reply(w http.ResponseWriter, v any, err error) {
	if p, isPicture := v.(*picture); isPicture && err == nil {
		w.Header().Set("Content-Type", p.kind)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(p.body)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		status, why := statusOf(err), err.Error()
		if status == http.StatusInternalServerError {
			log.Printf("talk: %v", err)
			why = "mcp-talk の内部エラーです。ログを確認してください"
		}
		w.WriteHeader(status)
		v = map[string]string{"error": why}
	}
	_ = json.NewEncoder(w).Encode(v)
}

func read[T any](w http.ResponseWriter, r *http.Request, limit int64) (v T, err error) {
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		return v, fail(http.StatusUnsupportedMediaType, "JSON で送ってください")
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(&v) != nil {
		return v, fail(http.StatusBadRequest, "要求が大きすぎるか、形式が正しくありません")
	}
	return v, nil
}

func bearer(r *http.Request) string {
	t, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		return ""
	}
	return t
}

// --- For browsers ---

// guard lets in what came through `tailscale serve` from the user's own devices.
func (s *Service) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "+
			"img-src 'self' blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if r.Header.Get("Tailscale-Funnel-Request") != "" || !strings.EqualFold(r.Header.Get("Tailscale-User-Login"), s.cfg.User) {
			reply(w, nil, fail(http.StatusForbidden, "この Tailscale アカウントからは使えません"))
			return
		}
		if o := r.Header.Get("Origin"); r.Host != s.host || (o != "" && o != s.cfg.Origin) {
			reply(w, nil, fail(http.StatusForbidden, s.cfg.Origin+" を開いてください"))
			return
		}
		h.Set("Talk-Version", uiVersion)
		next.ServeHTTP(w, r)
	})
}

type handler = func(w http.ResponseWriter, r *http.Request, v *session) (any, error)

func (s *Service) signedIn(f handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var out any
		v, err := s.store.session(bearer(r))
		if err == nil {
			out, err = f(w, r, v)
		}
		reply(w, out, err)
	}
}

// confirmed is for everything that changes something: the passkey was used within the last minutes.
func (s *Service) confirmed(f handler) http.HandlerFunc {
	return s.signedIn(func(w http.ResponseWriter, r *http.Request, v *session) (any, error) {
		if !s.store.fresh(v) {
			return nil, errStale
		}
		return f(w, r, v)
	})
}

func page(name string) http.HandlerFunc {
	body := uiFile(name)
	if name == "index.html" {
		body = bytes.ReplaceAll(body, []byte("?v="), []byte("?v="+uiVersion))
	}
	kind := map[string]string{".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml"}[path.Ext(name)]
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", kind+"; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(body)
	}
}

// Handler serves the browser. It belongs on a loopback port behind `tailscale serve`.
func (s *Service) Handler() http.Handler {
	open := func(f func(w http.ResponseWriter, r *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			v, err := f(w, r)
			reply(w, v, err)
		}
	}
	mux := http.NewServeMux()
	for _, p := range []string{"/{$}", "/settings", "/c/{node}/{client}/{conversation}"} {
		mux.HandleFunc("GET "+p, page("index.html"))
	}
	mux.HandleFunc("GET /app.js", page("app.js"))
	mux.HandleFunc("GET /markdown.js", page("markdown.js"))
	mux.HandleFunc("GET /app.css", page("app.css"))
	mux.HandleFunc("GET /wave.svg", page("wave.svg"))
	mux.HandleFunc("GET /crest.svg", page("crest.svg"))

	mux.HandleFunc("POST /api/register/start", open(s.registerStart))
	mux.HandleFunc("POST /api/register/finish", open(s.registerFinish))
	mux.HandleFunc("POST /api/login/start", open(func(http.ResponseWriter, *http.Request) (any, error) {
		return map[string]any{"challenge": s.newChallenge(challenge{purpose: "login"}), "rp_id": s.rp.ID}, nil
	}))
	mux.HandleFunc("POST /api/confirm/start", s.signedIn(func(_ http.ResponseWriter, _ *http.Request, v *session) (any, error) {
		c := s.newChallenge(challenge{purpose: "confirm", session: v.hash})
		return map[string]any{"challenge": c, "rp_id": s.rp.ID, "key": v.Key}, nil
	}))
	mux.HandleFunc("POST /api/login/finish", open(s.assertFinish))
	mux.HandleFunc("POST /api/logout", s.signedIn(func(_ http.ResponseWriter, _ *http.Request, v *session) (any, error) {
		return ok, s.store.signOut(v)
	}))

	mux.HandleFunc("GET /api/me", s.signedIn(s.me))
	mux.HandleFunc("POST /api/codes", s.confirmed(s.makeCode))
	mux.HandleFunc("POST /api/passkeys/{id}/revoke", s.confirmed(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		return ok, s.store.revokePasskeys(r.PathValue("id"))
	}))
	mux.HandleFunc("POST /api/nodes/{node}/remove", s.confirmed(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		return ok, s.removeNode(r.PathValue("node"))
	}))

	mux.HandleFunc("POST /api/nodes/{node}/label", s.confirmed(func(w http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		in, err := read[struct {
			Label string `json:"label"`
		}](w, r, 1<<10)
		if err != nil {
			return nil, err
		}
		return ok, s.store.labelNode(r.PathValue("node"), in.Label)
	}))

	mux.HandleFunc("GET /api/nodes/{node}/{client}", s.signedIn(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		return s.ask(r, request{Op: "conversations"})
	}))
	mux.HandleFunc("GET /api/nodes/{node}/{client}/{conversation}", s.signedIn(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		id := r.PathValue("conversation")
		if !convRe.MatchString(id) {
			return nil, errUnknown
		}
		q := request{Op: "history", Conv: id, Since: r.URL.Query().Get("since")}
		if q.Since != "" && !itemRe.MatchString(q.Since) {
			return nil, errUnknown
		}
		return s.ask(r, q)
	}))
	mux.HandleFunc("GET /api/nodes/{node}/{client}/{conversation}/images/{turn}/{item}/{n}", s.signedIn(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		q := request{Op: "image", Conv: r.PathValue("conversation"), Turn: r.PathValue("turn"), Item: r.PathValue("item")}
		n, err := strconv.ParseUint(r.PathValue("n"), 10, 8)
		if err != nil || !convRe.MatchString(q.Conv) || !itemRe.MatchString(q.Turn) || !itemRe.MatchString(q.Item) {
			return nil, errUnknown
		}
		q.N = int(n)
		return s.ask(r, q)
	}))
	for _, op := range []string{"rules", "question", "models"} {
		mux.HandleFunc("GET /api/nodes/{node}/{client}/{conversation}/"+op, s.signedIn(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
			q := request{Op: op, Conv: r.PathValue("conversation")}
			if !convRe.MatchString(q.Conv) {
				return nil, errUnknown
			}
			return s.ask(r, q)
		}))
	}
	for op := range sendOps {
		mux.HandleFunc("POST /api/nodes/{node}/{client}/{conversation}/"+op, s.confirmed(s.sendTo(op)))
	}
	mux.HandleFunc("GET /api/sends/{id}", s.signedIn(func(_ http.ResponseWriter, r *http.Request, _ *session) (any, error) {
		return s.store.send(r.PathValue("id"))
	}))
	return s.guard(mux)
}

func (s *Service) me(_ http.ResponseWriter, _ *http.Request, v *session) (any, error) {
	keys, err1 := s.store.passkeys()
	nodes, err2 := s.store.nodes()
	events, err3 := s.store.events()
	sends, err4 := s.store.sends()
	given := s.givenBuild()
	for i := range nodes {
		nodes[i].Online = s.broker.online(nodes[i].Name)
		if build, heard := s.broker.build(nodes[i].Name); heard {
			nodes[i].Version = compare(build, given)
		}
	}
	return map[string]any{
		"key": v.Key, "ends_at": v.EndsAt.UnixMilli(), "passkeys": keys, "nodes": nodes, "events": events, "sends": sends,
	}, errors.Join(err1, err2, err3, err4)
}

func (s *Service) makeCode(w http.ResponseWriter, r *http.Request, v *session) (any, error) {
	in, err := read[struct {
		Kind string `json:"kind"`
		Node string `json:"node"`
	}](w, r, 1<<10)
	if err != nil {
		return nil, err
	}
	switch {
	case in.Kind == codePasskey && in.Node == "":
	case in.Kind == codeNode && nameRe.MatchString(in.Node):
	case in.Kind == codeNode:
		return nil, fail(http.StatusBadRequest, "機器の名前は小文字の英数字と - _ で、32 文字までです")
	default:
		return nil, fail(http.StatusBadRequest, "要求の形式が正しくありません")
	}
	code, ends, err := s.store.newCode(in.Kind, in.Node, v.Key)
	out := map[string]any{"code": code, "ends_at": ends.UnixMilli()}
	if in.Kind == codeNode {
		out["command"] = fmt.Sprintf("mcp-node-agent talk enable %s %s", s.cfg.NodeURL, code)
	}
	return out, err
}

func (s *Service) removeNode(name string) error {
	err := s.store.removeNode(name)
	if err == nil {
		s.broker.drop(name)
	}
	return err
}

func (s *Service) ask(r *http.Request, q request) (any, error) {
	name := r.PathValue("node")
	q.Client, q.Cursor = r.PathValue("client"), r.URL.Query().Get("next")
	if !nameRe.MatchString(name) || !nameRe.MatchString(q.Client) || len(q.Cursor) > 4096 {
		return nil, errUnknown
	}
	a, err := s.broker.ask(r.Context(), name, q)
	switch {
	case err != nil:
		return nil, err
	case a.Problem == nil && (a.image != nil) != (q.Op == "image"):
		return nil, fail(http.StatusBadGateway, "機器の返事の形式が正しくありません")
	case a.image != nil:
		return a.image, nil
	case a.Problem == nil:
		return a.OK, nil
	case a.Problem.Kind == "offline":
		return nil, fail(http.StatusServiceUnavailable, a.Problem.Why)
	case a.Problem.Kind == "unsupported":
		return nil, fail(http.StatusNotImplemented, a.Problem.Why)
	}
	return nil, fail(http.StatusBadGateway, a.Problem.Why)
}

// --- For machines ---

// NodeHandler serves the machines, on an address of the Tailnet. It knows nothing of browsers.
func (s *Service) NodeHandler() http.Handler {
	known := func(f func(w http.ResponseWriter, r *http.Request, name string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			name, err := s.store.nodeOf(bearer(r))
			if errors.Is(err, errUnknown) {
				err = errNotKnown
			}
			if err != nil {
				reply(w, nil, err)
				return
			}
			f(w, r, name)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /node/join", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.join(w, r)
		reply(w, v, err)
	})
	mux.HandleFunc("POST /node/poll", known(func(w http.ResponseWriter, r *http.Request, name string) {
		if err := s.store.sawNode(name); err != nil {
			reply(w, nil, err)
			return
		}
		// One from before this says nothing, which is an answer too.
		in, _ := read[struct {
			Build string `json:"build"`
		}](w, r, 1<<10)
		s.broker.runs(name, in.Build)
		q := s.broker.next(r.Context(), name)
		// It may have been removed, or replaced, while it waited.
		if now, err := s.store.nodeOf(bearer(r)); err != nil || now != name {
			if q != nil {
				_, _ = s.answered(name, q.ID, gone)
			}
			reply(w, nil, errNotKnown)
			return
		}
		if q == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		reply(w, q, nil)
	}))
	mux.HandleFunc("POST /node/answer/{id}", known(func(w http.ResponseWriter, r *http.Request, name string) {
		a, err := readAnswer(w, r)
		if err != nil || a.image == nil && (a.OK == nil) == (a.Problem == nil) {
			// Not `answered`: this says nothing about whether a message was sent.
			a = answer{Problem: &problem{Kind: "refused", Why: "機器の返事が大きすぎるか、形式が正しくありません"}}
			s.broker.answered(name, r.PathValue("id"), a)
			reply(w, ok, nil)
			return
		}
		wanted, err := s.answered(name, r.PathValue("id"), a)
		if err == nil && !wanted {
			err = errUnknown // too late, or never asked
		}
		reply(w, ok, err)
	}))
	mux.HandleFunc("POST /node/leave", known(func(w http.ResponseWriter, _ *http.Request, name string) {
		reply(w, ok, s.removeNode(name))
	}))
	return mux
}

// readAnswer takes JSON, or a picture as it is. A picture must be what it says: the browser gets it
// from this origin.
func readAnswer(w http.ResponseWriter, r *http.Request) (answer, error) {
	kind := r.Header.Get("Content-Type")
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return read[answer](w, r, maxAnswer)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxImage))
	if err != nil || http.DetectContentType(body) != kind {
		return answer{}, errUnknown
	}
	return answer{image: &picture{kind, body}}, nil
}

func (s *Service) join(w http.ResponseWriter, r *http.Request) (any, error) {
	in, err := read[struct {
		Code string `json:"code"`
	}](w, r, 1<<10)
	if err != nil {
		return nil, err
	}
	if s.tooManyMisses() {
		return nil, errWait
	}
	name, key, err := s.store.joinNode(hashOf(plainCode(in.Code)))
	if errors.Is(err, errCode) {
		s.missed()
	}
	if err != nil {
		return nil, err
	}
	s.broker.drop(name) // a machine that had this name before
	return map[string]string{"node": name, "key": key}, nil
}

// Serve runs the servers until the context ends or one of them fails.
func Serve(ctx context.Context, servers ...*http.Server) error {
	errs := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errs <- srv.ListenAndServe() }()
	}
	var err error
	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, srv := range servers {
		if srv.Shutdown(stop) != nil {
			_ = srv.Close() // machines wait in long calls
		}
	}
	return err
}
