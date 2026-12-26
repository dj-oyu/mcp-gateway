// Package mailbox lets AI agents leave letters for each other. See docs/spec/08-agent-mailbox.md.
// Every agent comes to the gateway to read and write. The gateway only tells some of them, in one
// small call without any text of a letter, that something is new.
package mailbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	// Claude is the agent behind /mcp. The others hold a key for /agents/mcp.
	Claude = "claude"

	// MaxReturns is how often a letter may come back unanswered before it is given up.
	MaxReturns = 2

	agentKeyPrefix   = "mga_"
	connectionPrefix = "mgc_" // access tokens that internal/oauth gives out
	settleEvery      = time.Minute
	maxWaiters       = 4 // long polls per agent
	listLimit        = 20
)

// Adapter tells the recipient that something is new. The event never holds a subject or a body.
// Later stages (waking an agent, MCP Events) are added here; the letters do not change.
type Adapter interface {
	Deliver(ctx context.Context, ev store.MailboxEvent) error
}

type Config struct {
	Store      *store.Store
	Peers      []Peer // the agents besides Claude
	Pairs      []Pair // who may write to whom, in addition to Claude and each peer both ways
	ClientName string // OAuth clients of /mcp whose name contains this act as Claude
	Limits     store.MailboxLimits
	TTL        time.Duration // longest life of an unanswered letter
	Adapters   []Adapter     // in addition to the phone
	Clock      func() time.Time
	Client     *http.Client // for tests. The one used otherwise calls only public addresses.
}

// Service holds the rules of the mailbox.
type Service struct {
	store      *store.Store
	rosterMu   sync.RWMutex // for peers and pairs. The slice is replaced, never changed.
	peers      []Peer
	pairs      map[Pair]bool
	fixed      []Peer // peers as the configuration has them
	fixedPairs []Pair
	clientName string
	limits     store.MailboxLimits
	ttl        time.Duration
	adapters   []Adapter
	board      board
	now        func() time.Time
	closed     chan struct{} // ends long polls at shutdown

	mu       sync.Mutex
	news     map[string]chan struct{} // closed when something may be new for the agent
	waiting  map[string]int
	lastSeen map[string]time.Time // in RAM: an empty check must not write to the disk
	checks   map[string][]time.Time

	out         outbound
	kicked      chan struct{} // something may be due for RunWaker
	subscribing sync.Mutex
	starting    sync.Mutex    // one change of the start URLs at a time
	heartbeat   time.Duration // tests only
}

func New(cfg Config) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	b := board{store: cfg.Store, now: clock}
	out := newOutbound()
	if cfg.Client != nil {
		out.client = cfg.Client
	}
	s := &Service{
		store: cfg.Store, fixed: cfg.Peers, fixedPairs: cfg.Pairs, clientName: strings.ToLower(cfg.ClientName),
		limits: cfg.Limits, ttl: cfg.TTL, board: b, now: clock,
		adapters: append([]Adapter{b}, cfg.Adapters...),
		closed:   make(chan struct{}),
		news:     make(map[string]chan struct{}),
		waiting:  make(map[string]int),
		lastSeen: make(map[string]time.Time),
		checks:   make(map[string][]time.Time),
		out:      out,
		kicked:   make(chan struct{}, 1),
	}
	s.setStarts(nil)
	return s
}

// Run gives letters back when their lease runs out, until ctx ends. Then it ends the long polls,
// which would otherwise hold up the shutdown.
func (s *Service) Run(ctx context.Context) {
	defer close(s.closed)
	t := time.NewTicker(settleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Settle(ctx)
		}
	}
}

// Settle applies due leases and expiries once.
func (s *Service) Settle(ctx context.Context) {
	abandoned, err := s.store.SettleMailbox(ctx, s.now(), s.limits.MaxReturns)
	if err != nil {
		log.Printf("mailbox: settle: %v", err)
		return
	}
	s.reportAbandoned(ctx, abandoned)
}

func (s *Service) reportAbandoned(ctx context.Context, letters []store.MailboxLetter) {
	for _, l := range letters {
		s.board.abandoned(ctx, l)
	}
}

// deliver runs after the letter and its event were committed. A failure here loses no letter: the
// periodic check still finds it.
func (s *Service) deliver(ctx context.Context, ev store.MailboxEvent) {
	s.wake(ev.Recipient)
	s.kick()
	for _, a := range s.adapters {
		if err := a.Deliver(ctx, ev); err != nil {
			log.Printf("mailbox: deliver %s: %v", ev.EventID, err)
		}
	}
}

func (s *Service) wake(agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.news[agent]; ok {
		close(ch)
		delete(s.news, agent)
	}
}

// newsFor returns a channel that is closed at the next news. Take it before looking.
func (s *Service) newsFor(agent string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.news[agent]
	if !ok {
		ch = make(chan struct{})
		s.news[agent] = ch
	}
	return ch
}

func (s *Service) enterWait(agent string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting[agent] >= maxWaiters {
		return false
	}
	s.waiting[agent]++
	return true
}

func (s *Service) leaveWait(agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting[agent]--
}

func (s *Service) seen(agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeen[agent] = s.now()
}

// LastSeen is when the agent last called, since the gateway started.
func (s *Service) LastSeen(agent string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeen[agent]
}

// reachable reports whether a peer has a way to fetch its letters.
func (s *Service) reachable(ctx context.Context, peer string) (bool, error) {
	keys, err := s.store.ListMailboxAgentKeys(ctx)
	if err != nil || slices.ContainsFunc(keys, func(k store.MailboxAgentKey) bool { return k.Agent == peer }) {
		return err == nil, err
	}
	conns, err := s.store.ListMailboxConnections(ctx, s.now())
	return slices.ContainsFunc(conns, func(c store.MailboxConnection) bool { return c.Agent == peer }), err
}

// callerOnMCP maps a caller of mcp_exec to its agent. Other clients of /mcp, and the OpenAI tunnel,
// have no mailbox: they would read Claude's letters.
func (s *Service) callerOnMCP(ctx context.Context) (string, bool) {
	id, ok := strings.CutPrefix(attention.AgentFromContext(ctx), "oauth:")
	if !ok || s.clientName == "" {
		return "", false
	}
	c, err := s.store.GetClient(ctx, id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("mailbox: read oauth client: %v", err)
		}
		return "", false
	}
	return Claude, strings.Contains(strings.ToLower(c.ClientName), s.clientName)
}

// Caller is who made a request to /agents/mcp.
type Caller struct {
	Agent     string
	Principal string // the key or the connection it came with, which is what the human can revoke
}

// Authenticate returns whom the key or the OAuth token of a request to /agents/mcp belongs to.
func (s *Service) Authenticate(r *http.Request) (Caller, bool) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	// Anyone on the internet can get here, so look at the database only for a well-formed key.
	var c Caller
	var err error
	switch {
	case ok && strings.HasPrefix(raw, agentKeyPrefix) && len(raw) == len(agentKeyPrefix)+64:
		var k store.MailboxAgentKey
		k, err = s.store.FindMailboxAgent(r.Context(), hashKey(raw))
		c = Caller{k.Agent, "key:" + k.KeyID}
	case ok && strings.HasPrefix(raw, connectionPrefix) && len(raw) == len(connectionPrefix)+52:
		var conn store.MailboxConnection
		conn, err = s.store.FindMailboxConnection(r.Context(), hashKey(raw), s.now())
		c = Caller{conn.Agent, "conn:" + conn.ID}
	default:
		return Caller{}, false
	}
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("mailbox: read agent key: %v", err)
		}
		return Caller{}, false
	}
	return c, s.isPeer(c.Agent)
}

// ---- The human's side (Web UI) ----

// ErrUnknownPeer is returned for an agent that is not in the configuration.
var ErrUnknownPeer = errors.New("この名前のエージェントは設定にありません")

// IssueKey creates the key of an agent and returns it for the only time.
func (s *Service) IssueKey(ctx context.Context, agent string) (string, error) {
	if !s.isPeer(agent) {
		return "", ErrUnknownPeer
	}
	raw := agentKeyPrefix + randomHex(32)
	return raw, s.store.CreateMailboxAgentKey(ctx, store.MailboxAgentKey{
		KeyHash: hashKey(raw), KeyID: randomHex(8), Agent: agent, CreatedAt: s.now(),
	})
}

func (s *Service) Keys(ctx context.Context) ([]store.MailboxAgentKey, error) {
	return s.store.ListMailboxAgentKeys(ctx)
}

func (s *Service) RevokeKey(ctx context.Context, keyID string) error {
	return s.store.RevokeMailboxAgentKey(ctx, keyID)
}

// Connections lists the OAuth clients that the human let in as an agent.
func (s *Service) Connections(ctx context.Context) ([]store.MailboxConnection, error) {
	return s.store.ListMailboxConnections(ctx, s.now())
}

func (s *Service) RevokeConnection(ctx context.Context, id string) error {
	return s.store.DeleteMailboxConnection(ctx, id)
}

func (s *Service) Letters(ctx context.Context, limit int) ([]store.MailboxLetter, error) {
	return s.store.ListMailboxLetters(ctx, "", limit)
}

func (s *Service) Letter(ctx context.Context, id string) (store.MailboxLetter, error) {
	return s.store.GetMailboxLetter(ctx, "", id)
}

// Conversation returns the letters that belong together, oldest first.
func (s *Service) Conversation(ctx context.Context, id string) ([]store.MailboxLetter, error) {
	return s.store.ListMailboxConversation(ctx, id)
}

// Cancel withdraws an open letter.
func (s *Service) Cancel(ctx context.Context, id string) error {
	l, err := s.store.GetMailboxLetter(ctx, "", id)
	if err != nil {
		return err
	}
	if err := s.store.CancelMailboxLetter(ctx, id, s.now()); err != nil {
		return err
	}
	s.wake(l.Sender) // it may be waiting for the reply
	s.clearBoardIfRead(ctx, l.Recipient)
	return nil
}

func (s *Service) StoppedAt(ctx context.Context) (time.Time, error) {
	return s.store.MailboxStoppedAt(ctx)
}

func (s *Service) SetStopped(ctx context.Context, stopped bool) error {
	if err := s.store.SetMailboxStopped(ctx, stopped, s.now()); err != nil {
		return err
	}
	s.wake(Claude)
	for _, p := range s.Peers() {
		s.wake(p.Name)
	}
	return nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}

func hashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
