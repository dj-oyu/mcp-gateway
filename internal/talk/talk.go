// Package talk lets one person read and continue conversations of AI apps from another device.
// It runs apart from the public gateway: another process, another user, other secrets.
// See docs/spec/07-conversation.md.
package talk

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	challengeLife = 5 * time.Minute
	maxChallenges = 100
	wrongCodes    = 10 // per minute, all callers together
)

type Config struct {
	Origin  string // what the browser shows, such as https://host.tailnet.ts.net:8444
	User    string // the only Tailscale login that is let in
	NodeURL string // how machines reach NodeHandler
	DB      string
	Setup   string // the folder of what the gateway hands to machines
	Clock   func() time.Time
}

type challenge struct {
	purpose string // "login" | "confirm" | "register"
	until   time.Time
	code    []byte // register: the hash of the code that allows it
	session []byte // confirm: the hash of the session that asked
}

type Service struct {
	cfg    Config
	rp     relyingParty
	host   string
	store  *store
	broker *broker

	mu         sync.Mutex
	challenges map[string]challenge
	misses     []time.Time
}

func New(cfg Config) (*Service, error) {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	rp, err := newRP(cfg.Origin)
	if err != nil {
		return nil, err
	}
	if cfg.User == "" {
		return nil, errors.New("the Tailscale login of the user is not set")
	}
	u, err := url.Parse(cfg.Origin)
	if err != nil {
		return nil, err
	}
	st, err := openStore(cfg.DB, cfg.Clock)
	if err != nil {
		return nil, err
	}
	return &Service{
		cfg: cfg, rp: rp, host: u.Host, store: st, broker: newBroker(cfg.Clock),
		challenges: map[string]challenge{},
	}, nil
}

func (s *Service) Close() error { return s.store.db.Close() }

// ConsoleCode and RevokeAll are for the command line on the gateway host.
func (s *Service) ConsoleCode() (string, time.Time, error) {
	return s.store.newCode(codePasskey, "", byConsole)
}

func (s *Service) RevokeAll() error { return s.store.revokePasskeys("") }

func (s *Service) newChallenge(c challenge) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	key, now := b64.EncodeToString(b), s.cfg.Clock()
	c.until = now.Add(challengeLife)
	s.mu.Lock()
	defer s.mu.Unlock()
	oldest := ""
	for k, v := range s.challenges {
		if !now.Before(v.until) {
			delete(s.challenges, k)
		} else if oldest == "" || v.until.Before(s.challenges[oldest].until) {
			oldest = k
		}
	}
	if len(s.challenges) >= maxChallenges {
		delete(s.challenges, oldest)
	}
	s.challenges[key] = c
	return key
}

// takeChallenge finds the challenge that the signed client data names. Each works once.
func (s *Service) takeChallenge(clientData []byte) (challenge, []byte, error) {
	var c struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(clientData, &c); err != nil {
		return challenge{}, nil, refuse("形式")
	}
	s.mu.Lock()
	v, ok := s.challenges[c.Challenge]
	delete(s.challenges, c.Challenge)
	s.mu.Unlock()
	raw, err := b64.DecodeString(c.Challenge)
	if !ok || err != nil || !s.cfg.Clock().Before(v.until) {
		return challenge{}, nil, refuse("期限切れ")
	}
	return v, raw, nil
}

func (s *Service) tooManyMisses() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, kept := s.cfg.Clock(), s.misses[:0]
	for _, t := range s.misses {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	s.misses = kept
	return len(kept) >= wrongCodes
}

func (s *Service) missed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.misses = append(s.misses, s.cfg.Clock())
}

// --- Passkey ceremonies ---

func (s *Service) registerStart(w http.ResponseWriter, r *http.Request) (any, error) {
	in, err := read[struct {
		Code string `json:"code"`
	}](w, r, 1<<10)
	if err != nil {
		return nil, err
	}
	if s.tooManyMisses() {
		return nil, errWait
	}
	code := hashOf(plainCode(in.Code))
	if !s.store.codeWorks(codePasskey, code) {
		s.missed()
		return nil, errCode
	}
	keys, err := s.store.passkeys()
	if err != nil {
		return nil, err
	}
	known := []string{}
	for _, k := range keys {
		known = append(known, k.ID)
	}
	return map[string]any{
		"challenge": s.newChallenge(challenge{purpose: "register", code: code}),
		"rp_id":     s.rp.ID, "user_id": rand.Text(), "known": known,
	}, nil
}

func (s *Service) registerFinish(w http.ResponseWriter, r *http.Request) (any, error) {
	in, err := read[struct {
		Name       string `json:"name"`
		AuthData   []byte `json:"auth_data"`
		ClientData []byte `json:"client_data"`
	}](w, r, 16<<10)
	if err != nil {
		return nil, err
	}
	c, raw, err := s.takeChallenge(in.ClientData)
	if err != nil {
		return nil, err
	}
	if c.purpose != "register" {
		return nil, refuse("別の手続き")
	}
	cred, err := s.rp.register(in.AuthData, in.ClientData, raw)
	if err != nil {
		return nil, err
	}
	name := []rune(strings.TrimSpace(in.Name))
	if len(name) == 0 {
		name = []rune("名前なし")
	}
	token, err := s.store.addPasskey(c.code, cred, string(name[:min(len(name), 40)]))
	return map[string]string{"token": token}, err
}

// assertFinish ends both signing in and confirming. The challenge says which one it was.
func (s *Service) assertFinish(w http.ResponseWriter, r *http.Request) (any, error) {
	in, err := read[struct {
		ID         string `json:"id"`
		AuthData   []byte `json:"auth_data"`
		ClientData []byte `json:"client_data"`
		Signature  []byte `json:"signature"`
	}](w, r, 16<<10)
	if err != nil {
		return nil, err
	}
	c, raw, err := s.takeChallenge(in.ClientData)
	if err != nil {
		return nil, err
	}
	var current *session
	switch c.purpose {
	case "login":
	case "confirm":
		if current, err = s.store.session(bearer(r)); err != nil {
			return nil, err
		}
		if string(current.hash) != string(c.session) {
			return nil, errSession
		}
	default:
		return nil, refuse("別の手続き")
	}
	pub, err := s.store.passkeyPub(in.ID)
	if err != nil {
		return nil, err
	}
	count, err := s.rp.assert(pub, in.AuthData, in.ClientData, in.Signature, raw)
	if err != nil {
		return nil, err
	}
	token, err := s.store.usePasskey(in.ID, count, current)
	return map[string]string{"token": token}, err
}
