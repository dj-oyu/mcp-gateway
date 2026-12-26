package mailbox

import (
	"context"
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

// allowed holds between any two agents that the user registered.
func (s *Service) allowed(from, to string) bool {
	return from != to && s.registered(from) && s.registered(to)
}

func (s *Service) registered(name string) bool { return name == Claude || s.isPeer(name) }

// Peers lists the agents besides Claude. Callers must not change the slice.
func (s *Service) Peers() []Peer {
	s.rosterMu.RLock()
	defer s.rosterMu.RUnlock()
	return s.peers
}

func (s *Service) isPeer(name string) bool {
	return slices.ContainsFunc(s.Peers(), func(p Peer) bool { return p.Name == name })
}

// recipientsOf lists whom an agent may write to: everyone else.
func (s *Service) recipientsOf(agent string) []string {
	var out []string
	if agent != Claude {
		out = append(out, Claude)
	}
	for _, p := range s.Peers() {
		if p.Name != agent {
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
	Reachable   bool     `json:"reachable"` // false: registered, but it has no way in yet
}

func (s *Service) agentsFor(ctx context.Context, agent string) ([]agentView, error) {
	alive, err := s.livePrincipals(ctx)
	if err != nil {
		return nil, err
	}
	canRead := map[string]bool{Claude: true}
	for _, name := range alive {
		canRead[name] = true
	}
	out := []agentView{}
	for _, name := range s.recipientsOf(agent) {
		p := s.peer(name) // Claude has no entry
		out = append(out, agentView{name, p.Title, p.Description, p.Skills, canRead[name]})
	}
	return out, nil
}
