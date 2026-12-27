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
}

// LoadStarts adds the agents and start URLs that the human entered to the peers of the configuration.
func (s *Service) LoadStarts(ctx context.Context) error {
	s.starting.Lock()
	defer s.starting.Unlock()
	return s.loadStarts(ctx)
}

func (s *Service) loadStarts(ctx context.Context) error {
	added, err := s.store.ListMailboxPeers(ctx)
	if err != nil {
		return err
	}
	starts, err := s.store.ListMailboxStarts(ctx)
	if err != nil {
		return err
	}
	s.setPeers(added, starts)
	return nil
}

func (s *Service) setPeers(added []store.MailboxPeer, starts []store.MailboxStart) {
	s.rosterMu.Lock()
	defer s.rosterMu.Unlock()
	peers := slices.Clone(s.fixed)
	find := func(name string) int { return slices.IndexFunc(peers, func(p Peer) bool { return p.Name == name }) }
	add := func(name, title string) int {
		peers = append(peers, Peer{Name: name, Title: title, Delivery: DeliveryEvents, WakeEvery: defaultWakeEvery, WakePerDay: defaultWakePerDay})
		return len(peers) - 1
	}
	for _, m := range added {
		if find(m.Agent) < 0 { // the configuration wins
			add(m.Agent, m.Title)
		}
	}
	for _, m := range starts {
		i := find(m.Agent)
		if i < 0 {
			i = add(m.Agent, "")
		} else if i < len(s.fixed) && peers[i].Delivery == DeliveryEvents {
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
	s.rosterMu.Lock()
	before := s.fixed
	s.fixed = peers
	s.rosterMu.Unlock()
	if err := s.loadStarts(ctx); err != nil {
		s.rosterMu.Lock()
		s.fixed = before
		s.rosterMu.Unlock()
		return err
	}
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
		return errAgentName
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

// RemoveStart forgets a start URL and its token. The agent stays.
func (s *Service) RemoveStart(ctx context.Context, agent string) error {
	s.starting.Lock()
	defer s.starting.Unlock()
	var stays *store.MailboxPeer
	if s.Added(agent) {
		stays = &store.MailboxPeer{Agent: agent, AddedAt: s.now()}
	}
	if err := s.store.DeleteMailboxStart(ctx, agent, stays); err != nil {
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
		out[i] = Start{Agent: m.Agent, Host: CallbackHost(m.URL), SetAt: m.SetAt}
	}
	return out, nil
}
