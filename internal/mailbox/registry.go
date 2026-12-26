package mailbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// The first limits for waking a peer. They are low on purpose: every wake costs its user money.
const (
	defaultWakeEvery  = 5 * time.Minute
	defaultWakePerDay = 20
	maxWakePerDay     = 200

	peersTick = 5 * time.Second
)

var peerNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

type peersFile struct {
	Peers []struct {
		Name        string   `json:"name"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Skills      []string `json:"skills"`
		Delivery    string   `json:"delivery"`
		WakeEvery   *int     `json:"wake_every_min"`
		WakePerDay  *int     `json:"wake_per_day"`
	} `json:"peers"`
	// Pairs once listed who may write to whom. Everyone may now; files that still have it stay valid.
	Pairs json.RawMessage `json:"pairs"`
}

// LoadPeers reads the registered agents. Without a file they are the given names, with defaults. The
// file holds nothing secret: the start URL and key of a peer come from getenv, and no error repeats
// them.
func LoadPeers(path string, names []string, getenv func(string) string) ([]Peer, error) {
	if path == "" {
		peers := make([]Peer, len(names))
		for i, name := range names {
			peers[i] = Peer{Name: name, Delivery: DeliveryPoll, WakeEvery: defaultWakeEvery, WakePerDay: defaultWakePerDay}
		}
		return peers, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("GW_MAILBOX_PEERS_FILE: %w", err)
	}
	var in peersFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("GW_MAILBOX_PEERS_FILE: %w", err)
	}
	if len(in.Pairs) > 0 {
		log.Print("mailbox: \"pairs\" in GW_MAILBOX_PEERS_FILE has no effect any more: all registered agents may write to each other")
	}
	known := map[string]bool{Claude: true}
	var peers []Peer
	for _, p := range in.Peers {
		fail := func(why string) ([]Peer, error) {
			return nil, fmt.Errorf("GW_MAILBOX_PEERS_FILE: agent %q: %s", p.Name, why)
		}
		// "human" is how the specs call the user, so an agent must not look like them.
		if !peerNameRe.MatchString(p.Name) || p.Name == "human" || known[p.Name] {
			return fail("names must be different, of lowercase letters, digits and -, and not claude or human")
		}
		known[p.Name] = true
		peer := Peer{
			Name: p.Name, Title: p.Title, Description: p.Description, Skills: p.Skills, Delivery: p.Delivery,
			WakeEvery: defaultWakeEvery, WakePerDay: defaultWakePerDay,
		}
		if utf8.RuneCountInString(p.Title) > 60 || utf8.RuneCountInString(p.Description) > 500 || len(p.Skills) > 20 {
			return fail("title, description or skills are too long")
		}
		if p.WakeEvery != nil {
			peer.WakeEvery = time.Duration(*p.WakeEvery) * time.Minute
		}
		if p.WakePerDay != nil {
			peer.WakePerDay = *p.WakePerDay
		}
		if peer.WakeEvery < time.Minute || peer.WakeEvery > 24*time.Hour || peer.WakePerDay < 1 || peer.WakePerDay > maxWakePerDay {
			return fail(fmt.Sprintf("wake_every_min must be 1 to 1440 and wake_per_day 1 to %d", maxWakePerDay))
		}
		switch p.Delivery {
		case "":
			peer.Delivery = DeliveryPoll
		case DeliveryPoll, DeliveryEvents:
		case DeliveryPost:
			suffix := strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_"))
			peer.WakeURL = strings.TrimSpace(getenv("GW_MAILBOX_WAKE_URL_" + suffix))
			peer.WakeKey = strings.TrimSpace(getenv("GW_MAILBOX_WAKE_KEY_" + suffix))
			if u, err := url.Parse(peer.WakeURL); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || peer.WakeKey == "" {
				return fail("delivery post needs GW_MAILBOX_WAKE_URL_" + suffix + " (https) and GW_MAILBOX_WAKE_KEY_" + suffix)
			}
		default:
			return fail("delivery must be poll, events or post")
		}
		peers = append(peers, peer)
	}
	return peers, nil
}

// WatchPeers applies changes of the file until ctx ends. A file that cannot be used changes nothing.
func (s *Service) WatchPeers(ctx context.Context, path string, getenv func(string) string) {
	t := time.NewTicker(peersTick)
	defer t.Stop()
	for seen := ""; ; {
		seen = s.checkPeers(ctx, path, seen, getenv)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkPeers reads the file again if it is not the one seen last, and returns what it has seen.
func (s *Service) checkPeers(ctx context.Context, path, seen string, getenv func(string) string) string {
	now := "missing"
	if fi, err := os.Stat(path); err == nil {
		now = fmt.Sprint(fi.ModTime().UnixNano(), fi.Size())
	}
	if now == seen {
		return seen
	}
	peers, err := LoadPeers(path, nil, getenv)
	if err != nil {
		log.Printf("mailbox: keeping the agents as they are: %v", err)
		return now
	}
	if err := s.SetPeers(ctx, peers); err != nil {
		log.Printf("mailbox: read start URLs: %v", err)
		return seen // try again
	}
	return now
}
