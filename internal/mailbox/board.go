package mailbox

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	boardPrincipal = "mailbox"
	inboxSource    = "mcp/mailbox/inbox"
)

// board puts what the human should know on the existing list of docs/spec/06-attention.md, which
// also rings the phone. It never repeats a subject or a body: those end up on a lock screen.
type board struct {
	store *store.Store
	now   func() time.Time
}

// Deliver implements Adapter for Claude, who has no way to be woken in this stage.
func (b board) Deliver(ctx context.Context, ev store.MailboxEvent) error {
	if ev.Recipient != Claude {
		return nil
	}
	what := map[string]string{"request": "依頼", "notice": "お知らせ", "reply": "返事", "question": "質問", "answer": "質問への答え"}[ev.Kind]
	return b.record(ctx, ev.EventID, inboxSource, "エージェントの受信箱", "done",
		ev.Sender+" から"+what+"が届きました。Claude に「受信箱を見て」と伝えると読みます。", ev.LetterID)
}

// inboxRead takes the entry away once Claude has read everything.
func (b board) inboxRead(ctx context.Context) error { return b.resolve(ctx, inboxSource) }

func (b board) resolve(ctx context.Context, source string) error {
	open, err := b.store.ListOpenAttentionItems(ctx)
	if err != nil {
		return err
	}
	for _, it := range open {
		if it.Event.SourceID != source {
			continue
		}
		// `running` resolves the entry; `closed` keeps the source from being shown as working.
		for _, kind := range []string{"running", "closed"} {
			if err := b.record(ctx, it.ItemID+"/"+kind, source, "", kind, "", ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b board) conversationStopped(ctx context.Context, conversation string) {
	b.alert(ctx, conversation+"/limit", "エージェントの会話", "blocked",
		"エージェント同士の会話が上限の通数で止まりました。受信箱の画面で読めます。続けるなら、頼んだ側のエージェントに、新しい会話で頼み直すよう伝えてください。", conversation)
}

func (b board) abandoned(ctx context.Context, l store.MailboxLetter) {
	b.alert(ctx, l.LetterID+"/abandoned", "エージェントの手紙", "failed",
		l.Recipient+" が "+l.Sender+" からの手紙を受け取ったまま、返事をせずに止まりました。手紙は期限切れにしました。", l.LetterID)
}

// dayLimit tells the human that an agent used up its letters of 24 hours, at the first letter that
// is refused. It is `failed` and not `blocked`, because that would ring a second time after 30
// minutes. An agent that keeps trying stays at the limit for days, so it rings once in 24 hours.
func (b board) dayLimit(ctx context.Context, agent string, limit int) {
	source := "mcp/mailbox/day-limit/" + agent
	sources, err := b.store.ListAttentionSources(ctx)
	if err != nil {
		log.Printf("mailbox: alert the daily limit of %s: %v", agent, err)
		return
	}
	var last time.Time
	for _, src := range sources {
		if src.SourceID == source {
			last = src.StateAt
		}
	}
	if !last.IsZero() && b.now().Sub(last) < 24*time.Hour {
		return
	}
	// The id holds the time of the alert before, so calls at the same moment still make one entry.
	if err := b.record(ctx, fmt.Sprintf("%s/after/%d", source, last.Unix()), source, agent+" の送信", "failed",
		fmt.Sprintf("%s が、24 時間に送れる上限の %d 通に達しました。これ以上は、時間がたつまで送れません。受信箱の画面で、やり取りが続きすぎていないか確かめてください。", agent, limit), ""); err != nil {
		log.Printf("mailbox: alert the daily limit of %s: %v", agent, err)
	}
}

func hostSource(agent, host string) string {
	return "mcp/mailbox/host/" + hashKey(agent + " " + host)[:16]
}

// hostAsked tells the human that an agent wants to be told at a new host. The name of the host came
// from outside, so it is only on the mailbox screen.
func (b board) hostAsked(ctx context.Context, agent, host string, at time.Time) {
	if err := b.record(ctx, hostSource(agent, host)+at.String(), hostSource(agent, host), "エージェントの受信箱", "blocked",
		agent+" が、新着の知らせを受け取る送り先の許可を求めています。受信箱の画面で確かめてください。", ""); err != nil {
		log.Printf("mailbox: alert host: %v", err)
	}
}

func (b board) alert(ctx context.Context, id, label, kind, text, ref string) {
	if err := b.record(ctx, id, "mcp/mailbox/"+ref, label, kind, text, ref); err != nil {
		log.Printf("mailbox: alert %s: %v", id, err)
	}
}

// record is idempotent on id, so a repeated delivery rings once.
func (b board) record(ctx context.Context, id, source, label, kind, text, ref string) error {
	needs := ""
	if kind == "blocked" || kind == "failed" || kind == "done" {
		needs = "review"
	}
	_, err := b.store.RecordAttentionEvent(ctx, store.AttentionEvent{
		Principal: boardPrincipal, EventID: hashKey(id)[:32], SourceID: source, Label: label,
		Kind: kind, Needs: needs, Text: text, Ref: ref,
	}, b.now())
	return err
}
