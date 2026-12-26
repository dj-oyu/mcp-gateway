package mailbox

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/config"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// maxStarts bounds the start URLs from the Web UI.
const maxStarts = 20

// StartError says what is wrong with an entry. It never repeats the URL or the token.
type StartError string

func (e StartError) Error() string { return string(e) }

// Start is a start URL as the human may see it.
type Start struct {
	Agent string
	Host  string
	SetAt time.Time
	Added bool // the agent is registered only through this entry
}

// LoadStarts adds what was entered in the Web UI to the peers of the configuration.
func (s *Service) LoadStarts(ctx context.Context) error {
	s.starting.Lock()
	defer s.starting.Unlock()
	return s.loadStarts(ctx)
}

func (s *Service) loadStarts(ctx context.Context) error {
	starts, err := s.store.ListMailboxStarts(ctx)
	if err == nil {
		s.setStarts(starts)
	}
	return err
}

func (s *Service) setStarts(starts []store.MailboxStart) {
	s.rosterMu.Lock()
	defer s.rosterMu.Unlock()
	peers := slices.Clone(s.fixed)
	for _, m := range starts {
		i := slices.IndexFunc(peers, func(p Peer) bool { return p.Name == m.Agent })
		switch {
		case i < 0:
			peers = append(peers, Peer{Name: m.Agent, WakeEvery: defaultWakeEvery, WakePerDay: defaultWakePerDay})
			i = len(peers) - 1
		case peers[i].Delivery == DeliveryEvents:
			continue // the configuration changed after the entry was made
		}
		peers[i].Delivery, peers[i].WakeURL, peers[i].WakeKey = DeliveryPost, m.URL, m.Token
	}
	s.peers = peers
}

// SetPeers replaces the agents of the configuration while the gateway runs. Everyone sees the change
// at the next call.
func (s *Service) SetPeers(ctx context.Context, peers []Peer) error {
	s.starting.Lock()
	defer s.starting.Unlock()
	starts, err := s.store.ListMailboxStarts(ctx)
	if err != nil {
		return err
	}
	s.rosterMu.Lock()
	s.fixed = peers
	s.rosterMu.Unlock()
	s.setStarts(starts)
	s.kick()
	return nil
}

func (s *Service) fixedPeer(name string) (Peer, bool) {
	s.rosterMu.RLock()
	defer s.rosterMu.RUnlock()
	i := slices.IndexFunc(s.fixed, func(p Peer) bool { return p.Name == name })
	if i < 0 {
		return Peer{}, false
	}
	return s.fixed[i], true
}

// SetStart registers the start URL and its token for an agent, or replaces them. An agent that the
// configuration does not know becomes a peer at once.
func (s *Service) SetStart(ctx context.Context, agent, rawURL, token string) error {
	agent, rawURL, token = strings.TrimSpace(agent), strings.TrimSpace(rawURL), strings.TrimSpace(token)
	if len(token) > 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:]) // copied together with the word in front of it
	}
	if !config.ValidAgentName(agent) {
		return StartError("名前は英小文字で始まる 32 文字以内の英小文字、数字、- にしてください。claude と、admin や human のように利用者と紛れる名前は使えません")
	}
	if _, e := callback(rawURL); e != nil {
		return StartError("Webhook の URL は https:// で始まるものを、そのまま貼ってください")
	}
	if token == "" || len(token) > 4096 || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return StartError("トークンが空か、空白や使えない文字が入っています")
	}
	if p, ok := s.fixedPeer(agent); ok && p.Delivery == DeliveryEvents {
		return StartError(agent + " には MCP Events で知らせるので、起動用の URL は登録できません")
	}
	s.starting.Lock()
	defer s.starting.Unlock()
	starts, err := s.store.ListMailboxStarts(ctx)
	if err != nil {
		return err
	}
	if len(starts) >= maxStarts && !slices.ContainsFunc(starts, func(m store.MailboxStart) bool { return m.Agent == agent }) {
		return StartError("登録が多すぎます。使っていないものを削除してください")
	}
	if err := s.store.PutMailboxStart(ctx, store.MailboxStart{Agent: agent, URL: rawURL, Token: token, SetAt: s.now()}); err != nil {
		return err
	}
	if err := s.loadStarts(ctx); err != nil {
		return err
	}
	s.kick()
	return nil
}

// RemoveStart forgets a start URL and its token. An agent that was added with it goes too, together
// with its key and its connections; its letters stay.
func (s *Service) RemoveStart(ctx context.Context, agent string) error {
	_, fixed := s.fixedPeer(agent)
	s.starting.Lock()
	defer s.starting.Unlock()
	if err := s.store.DeleteMailboxStart(ctx, agent, !fixed); err != nil {
		return err
	}
	return s.loadStarts(ctx)
}

// Starts lists the entries of the Web UI.
func (s *Service) Starts(ctx context.Context) ([]Start, error) {
	starts, err := s.store.ListMailboxStarts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Start, len(starts))
	for i, m := range starts {
		_, fixed := s.fixedPeer(m.Agent)
		out[i] = Start{Agent: m.Agent, Host: CallbackHost(m.URL), SetAt: m.SetAt, Added: !fixed}
	}
	return out, nil
}
