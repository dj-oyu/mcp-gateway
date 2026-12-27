package mailbox

import (
	"context"
	"log"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dj-oyu/mcp-gateway/internal/config"
	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// The human adds agents on the pages of the gateway, without touching the configuration. See
// docs/spec/08-agent-mailbox.md §6.2.

const (
	maxAdded      = 50
	maxTitleRunes = 60 // as in the file of peers
	maxNameLen    = 32

	errAgentName = StartError("名前は英小文字で始まる 32 文字以内の英小文字、数字、- にしてください。claude と、admin や human のように利用者と紛れる名前は使えません")
)

// AddAgent registers an agent. Everyone sees it at once. It has no access until the human allows a
// connection or issues a key.
func (s *Service) AddAgent(ctx context.Context, name, title string) error {
	name, title = strings.TrimSpace(name), strings.TrimSpace(title)
	if !config.ValidAgentName(name) {
		return errAgentName
	}
	if err := checkTitle(title); err != nil {
		return err
	}
	s.starting.Lock()
	defer s.starting.Unlock()
	if s.isPeer(name) {
		return StartError("「" + name + "」はもう使われています。別の名前にするか、その相手を選んでください")
	}
	if len(s.Peers()) >= maxAdded {
		return StartError("登録が多すぎます。使っていない相手を削除してください")
	}
	if err := s.store.AddMailboxPeer(ctx, store.MailboxPeer{Agent: name, Title: title, AddedAt: s.now()}); err != nil {
		return err
	}
	log.Printf("mailbox: the user added the agent %s", name)
	return s.loadStarts(ctx)
}

// SetTitle changes how people and other agents see an added agent. Its name stays, because letters
// and posts carry it.
func (s *Service) SetTitle(ctx context.Context, name, title string) error {
	title = strings.TrimSpace(title)
	if err := checkTitle(title); err != nil {
		return err
	}
	s.starting.Lock()
	defer s.starting.Unlock()
	if !s.Added(name) {
		return store.ErrNotFound
	}
	if err := s.store.PutMailboxPeer(ctx, store.MailboxPeer{Agent: name, Title: title, AddedAt: s.now()}); err != nil {
		return err
	}
	return s.loadStarts(ctx)
}

// RemoveAgent forgets an added agent with its start URL, its key and its connections. Its letters stay.
func (s *Service) RemoveAgent(ctx context.Context, name string) error {
	s.starting.Lock()
	defer s.starting.Unlock()
	if !s.Added(name) {
		return store.ErrNotFound
	}
	if err := s.store.DeleteMailboxPeer(ctx, name); err != nil {
		return err
	}
	log.Printf("mailbox: the user removed the agent %s", name)
	if err := s.loadStarts(ctx); err != nil {
		return err
	}
	s.kick()
	return nil
}

// Added reports whether the agent was registered on a page, and not by the configuration.
func (s *Service) Added(name string) bool {
	_, fixed := s.fixedPeer(name)
	return !fixed && s.isPeer(name)
}

// SuggestAgent makes a free name and a title out of what an app calls itself. The name is empty when
// nothing usable is left.
func (s *Service) SuggestAgent(client string) (name, title string) {
	title = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !printable(r) {
			return -1
		}
		return r
	}, client))
	if r := []rune(title); len(r) > maxTitleRunes {
		title = strings.TrimSpace(string(r[:maxTitleRunes]))
	}
	words := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
	base := strings.TrimLeft(strings.Join(words, "-"), "0123456789-")
	for _, end := range []string{"", "-2", "-3", "-4", "-5", "-6", "-7", "-8", "-9"} {
		try := strings.TrimRight(base[:min(len(base), maxNameLen-len(end))], "-") + end
		if !config.ValidAgentName(try) {
			break
		}
		if !s.isPeer(try) {
			return try, title
		}
	}
	return "", title
}

func printable(r rune) bool {
	return r != unicode.ReplacementChar && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r)
}

func checkTitle(title string) error {
	if utf8.RuneCountInString(title) > maxTitleRunes || strings.ContainsFunc(title, func(r rune) bool { return !printable(r) }) {
		return StartError("表示名は改行なしの 60 文字以内にしてください")
	}
	return nil
}
