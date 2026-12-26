package mailbox

import (
	"slices"
	"time"
)

// Peer is one outside agent, as the user registered it. See docs/spec/08-agent-mailbox.md §6.1.
type Peer struct {
	Name        string
	Title       string   // for people
	Description string   // what it is good for
	Skills      []string // what it can be asked for
	Delivery    string   // how it learns of a letter: poll | events | post
	WakeEvery   time.Duration
	WakePerDay  int
	WakeURL     string // post only; secret, never shown or logged
	WakeKey     string // post only; secret, never shown or logged
}

// Ways to tell a peer that something is new. Whichever is chosen, the peer may also look by itself.
const (
	DeliveryPoll   = "poll"   // it looks from time to time
	DeliveryEvents = "events" // it subscribes with MCP Events
	DeliveryPost   = "post"   // the gateway calls its start URL
)

// Pair allows one agent to start a letter to another. The reply needs no pair of its own.
type Pair struct{ From, To string }

func (s *Service) allowed(from, to string) bool {
	s.rosterMu.RLock()
	defer s.rosterMu.RUnlock()
	return from != to && s.pairs[Pair{from, to}]
}

// Peers lists the agents besides Claude. Callers must not change the slice.
func (s *Service) Peers() []Peer {
	s.rosterMu.RLock()
	defer s.rosterMu.RUnlock()
	return s.peers
}

func (s *Service) isPeer(name string) bool {
	return slices.ContainsFunc(s.Peers(), func(p Peer) bool { return p.Name == name })
}

// recipientsOf lists whom an agent may write to.
func (s *Service) recipientsOf(agent string) []string {
	var out []string
	if s.allowed(agent, Claude) {
		out = append(out, Claude)
	}
	for _, p := range s.Peers() {
		if s.allowed(agent, p.Name) {
			out = append(out, p.Name)
		}
	}
	return out
}

// agentView introduces an agent to another one.
type agentView struct {
	Name        string   `json:"name"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Skills      []string `json:"skills,omitempty"`
}

func (s *Service) agentsFor(agent string) []agentView {
	out := []agentView{}
	for _, name := range s.recipientsOf(agent) {
		v := agentView{Name: name}
		for _, p := range s.Peers() {
			if p.Name == name {
				v = agentView{p.Name, p.Title, p.Description, p.Skills}
			}
		}
		out = append(out, v)
	}
	return out
}
