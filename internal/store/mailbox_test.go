package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

var mbxLimits = MailboxLimits{
	Lease: 15 * time.Minute, MaxReturns: 2, PerConversation: 6, PerHour: 30, PerDay: 100, OpenPerPair: 5,
}

type mbxFixture struct {
	*testing.T
	st  *Store
	ctx context.Context
	now time.Time
}

func newMbx(t *testing.T) *mbxFixture {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &mbxFixture{t, st, context.Background(), time.Unix(1_800_000_000, 0)}
}

func (f *mbxFixture) draft(from, to, kind, body string) MailboxDraft {
	return MailboxDraft{Sender: from, Recipient: to, Kind: kind, Subject: "s", Body: body, ExpiresAt: f.now.Add(24 * time.Hour)}
}

func (f *mbxFixture) send(d MailboxDraft) MailboxLetter {
	f.Helper()
	l, ev, created, err := f.st.SendMailboxLetter(f.ctx, d, f.now, mbxLimits)
	if err != nil || !created || ev.LetterID != l.LetterID || ev.Recipient != d.Recipient {
		f.Fatalf("send: %+v %+v created=%v err=%v", l, ev, created, err)
	}
	return l
}

func (f *mbxFixture) take(agent string) (MailboxLetter, bool, []MailboxLetter) {
	f.Helper()
	l, found, gone, err := f.st.TakeMailbox(f.ctx, agent, f.now, mbxLimits)
	if err != nil {
		f.Fatal(err)
	}
	return l, found, gone
}

func (f *mbxFixture) reply(agent, id, body string) error {
	_, _, _, err := f.st.ReplyMailboxLetter(f.ctx, agent, id, "ok", body, f.now, mbxLimits)
	return err
}

func (f *mbxFixture) changes() int {
	f.Helper()
	var n int
	if err := f.st.db.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
		f.Fatal(err)
	}
	return n
}

func (f *mbxFixture) count(table string) int {
	f.Helper()
	var n int
	if err := f.st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		f.Fatal(err)
	}
	return n
}

func TestMailboxRoundTrip(t *testing.T) {
	f := newMbx(t)
	sent := f.send(f.draft("claude", "muse", "request", "date?"))
	if _, found, _ := f.take("claude"); found {
		t.Fatal("the sender must not receive its own letter")
	}
	if err := f.reply("muse", sent.LetterID, "x"); !errors.Is(err, ErrMailboxNotReceived) {
		t.Fatalf("reply before receiving: %v", err)
	}
	got, found, _ := f.take("muse")
	if !found || got.LetterID != sent.LetterID || got.Body != "date?" || got.State != "received" || !got.LeaseUntil.Equal(f.now.Add(15*time.Minute)) {
		t.Fatalf("take = %+v found=%v", got, found)
	}
	if _, found, _ := f.take("muse"); found {
		t.Fatal("a leased letter must be hidden")
	}
	if err := f.reply("claude", sent.LetterID, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("only the recipient may reply: %v", err)
	}
	if err := f.reply("muse", sent.LetterID, "today"); err != nil {
		t.Fatal(err)
	}
	if _, _, created, err := f.st.ReplyMailboxLetter(f.ctx, "muse", sent.LetterID, "ok", "today", f.now, mbxLimits); err != nil || created {
		t.Fatalf("a repeated reply must change nothing: created=%v err=%v", created, err)
	}
	if err := f.reply("muse", sent.LetterID, "other"); !errors.Is(err, ErrMailboxReplied) {
		t.Fatalf("second reply: %v", err)
	}
	ans, found, _ := f.take("claude")
	if !found || ans.LetterID != sent.LetterID || ans.ReplyBody != "today" || ans.State != "replied" {
		t.Fatalf("answer = %+v found=%v", ans, found)
	}
	if _, found, _ := f.take("claude"); found {
		t.Fatal("a reply is delivered once")
	}
	if l, n := f.count("mbx_letters"), f.count("mbx_events"); l != 1 || n != 2 {
		t.Fatalf("letters=%d events=%d", l, n)
	}
}

func TestMailboxResendIsOneLetterAndOneEvent(t *testing.T) {
	f := newMbx(t)
	keyed := f.draft("claude", "muse", "request", "a")
	keyed.IdemKey = "k1"
	first := f.send(keyed)
	plain := f.draft("claude", "muse", "request", "b")
	second := f.send(plain)
	before := f.changes()
	for _, c := range []struct {
		d    MailboxDraft
		want string
	}{{keyed, first.LetterID}, {plain, second.LetterID}} {
		l, _, created, err := f.st.SendMailboxLetter(f.ctx, c.d, f.now, mbxLimits)
		if err != nil || created || l.LetterID != c.want {
			t.Fatalf("resend = %+v created=%v err=%v", l, created, err)
		}
	}
	if f.changes() != before || f.count("mbx_letters") != 2 || f.count("mbx_events") != 2 {
		t.Fatal("a resend must write nothing")
	}
	keyed.Body = "changed"
	if _, _, _, err := f.st.SendMailboxLetter(f.ctx, keyed, f.now, mbxLimits); !errors.Is(err, ErrMailboxKeyReused) {
		t.Fatalf("reused key: %v", err)
	}
	// Once answered, the same words are a new request.
	f.take("muse")
	f.take("muse")
	if err := f.reply("muse", second.LetterID, "ok"); err != nil {
		t.Fatal(err)
	}
	if again := f.send(plain); again.LetterID == second.LetterID {
		t.Fatal("a closed letter must not swallow a new one")
	}
}

func TestMailboxLeaseReturnsThenGivesUp(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	f.now = f.now.Add(15 * time.Minute)
	if l, found, gone := f.take("muse"); !found || l.Returns != 1 || len(gone) != 0 {
		t.Fatalf("first return: %+v found=%v gone=%v", l, found, gone)
	}
	f.now = f.now.Add(15 * time.Minute)
	gone, err := f.st.SettleMailbox(f.ctx, f.now, mbxLimits.MaxReturns)
	if err != nil || len(gone) != 1 || gone[0].LetterID != id {
		t.Fatalf("second return: %+v err=%v", gone, err)
	}
	if _, found, _ := f.take("muse"); found {
		t.Fatal("an expired letter must not be received")
	}
	if err := f.reply("muse", id, "late"); !errors.Is(err, ErrMailboxClosed) {
		t.Fatalf("late reply: %v", err)
	}
}

// A request that its recipient drops must not hold up the letters behind it.
func TestMailboxReturnedLetterGoesToTheBack(t *testing.T) {
	f := newMbx(t)
	dropped := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	f.now = f.now.Add(5 * time.Minute)
	second := f.send(f.draft("claude", "muse", "request", "b")).LetterID
	f.now = f.now.Add(10 * time.Minute)
	if _, err := f.st.SettleMailbox(f.ctx, f.now, mbxLimits.MaxReturns); err != nil {
		t.Fatal(err)
	}
	// Sent after the return, in the same second: it waits its turn, so the returned one is not starved.
	third := f.send(f.draft("claude", "muse", "notice", "c")).LetterID
	for i, want := range []string{second, dropped, third} {
		if l, found, _ := f.take("muse"); !found || l.LetterID != want {
			t.Fatalf("take %d = %+v found=%v, want %s", i, l, found, want)
		}
	}
	if _, found, _ := f.take("muse"); found {
		t.Fatal("everything was handed over")
	}
}

// Replies and questions queue with letters, and one whose event is gone is still handed over, first.
func TestMailboxTakesInTheOrderOfTheEvents(t *testing.T) {
	f := newMbx(t)
	asked := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	letter := f.send(f.draft("muse", "claude", "notice", "b")).LetterID
	if err := f.reply("muse", asked, "done"); err != nil {
		t.Fatal(err)
	}
	last := f.send(f.draft("muse", "claude", "notice", "c")).LetterID
	if _, err := f.st.db.Exec(`DELETE FROM mbx_events WHERE letter_id = ?`, last); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{last, letter, asked} {
		if l, found, _ := f.take("claude"); !found || l.LetterID != want {
			t.Fatalf("take %d = %+v found=%v, want %s", i, l, found, want)
		}
	}
}

func TestMailboxLateWorkerMayStillReply(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	f.now = f.now.Add(16 * time.Minute)
	if _, err := f.st.SettleMailbox(f.ctx, f.now, 2); err != nil {
		t.Fatal(err)
	}
	if err := f.reply("muse", id, "done"); err != nil {
		t.Fatalf("the work was done, so the answer counts: %v", err)
	}
}

func TestMailboxExpiry(t *testing.T) {
	f := newMbx(t)
	unread := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.send(f.draft("claude", "muse", "notice", "n"))
	f.now = f.now.Add(24 * time.Hour)
	if c, _ := f.st.CheckMailbox(f.ctx, "muse", -1, f.now); c.Unread() != 0 {
		t.Fatalf("expired letters are not new: %+v", c)
	}
	if _, found, gone := f.take("muse"); found || len(gone) != 0 {
		t.Fatalf("found=%v gone=%v", found, gone)
	}
	if l, err := f.st.GetMailboxLetter(f.ctx, "claude", unread); err != nil || l.State != "expired" {
		t.Fatalf("%+v %v", l, err)
	}
}

func TestMailboxHidesLettersOfOthers(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	if _, err := f.st.GetMailboxLetter(f.ctx, "other", id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if l, _ := f.st.ListMailboxLetters(f.ctx, "other", 10); len(l) != 0 {
		t.Fatalf("list: %+v", l)
	}
	if c, _ := f.st.CheckMailbox(f.ctx, "other", -1, f.now); c.Unread() != 0 || c.Cursor != 0 {
		t.Fatalf("check: %+v", c)
	}
	if _, found, _ := f.take("other"); found {
		t.Fatal("take")
	}
	if l, err := f.st.GetMailboxLetter(f.ctx, "", id); err != nil || l.Body != "a" {
		t.Fatalf("the human sees everything: %+v %v", l, err)
	}
}

func TestMailboxConversationLimitAlwaysLeavesRoomForTheReply(t *testing.T) {
	f := newMbx(t)
	d := f.draft("claude", "muse", "request", "1")
	for i := 1; i <= 3; i++ {
		d.Body = fmt.Sprint(i)
		l := f.send(d)
		if l.Hop != 2*i-1 {
			t.Fatalf("hop = %d", l.Hop)
		}
		d.ConversationID = l.ConversationID
		f.take("muse")
		if err := f.reply("muse", l.LetterID, "r"); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"request", "notice"} {
		d.Kind, d.Body = kind, "7"
		if _, _, _, err := f.st.SendMailboxLetter(f.ctx, d, f.now, mbxLimits); !errors.Is(err, ErrMailboxHopLimit) {
			t.Fatalf("%s beyond the limit: %v", kind, err)
		}
	}

	// Five letters used: a sixth request could never be answered, a notice still fits.
	g := newMbx(t)
	n := g.send(g.draft("claude", "muse", "notice", "0"))
	for i := 1; i < 5; i++ {
		d := g.draft("claude", "muse", "notice", fmt.Sprint(i))
		d.ConversationID = n.ConversationID
		g.send(d)
	}
	last := g.draft("muse", "claude", "request", "q")
	last.ConversationID = n.ConversationID
	if _, _, _, err := g.st.SendMailboxLetter(g.ctx, last, g.now, mbxLimits); !errors.Is(err, ErrMailboxHopLimit) {
		t.Fatalf("unanswerable request: %v", err)
	}
	last.Kind = "notice"
	g.send(last)
}

func TestMailboxLimits(t *testing.T) {
	f := newMbx(t)
	stranger := f.draft("claude", "muse", "notice", "x")
	stranger.ConversationID = "cnv_unknown"
	if _, _, _, err := f.st.SendMailboxLetter(f.ctx, stranger, f.now, mbxLimits); !errors.Is(err, ErrMailboxConversation) {
		t.Fatalf("unknown conversation: %v", err)
	}
	for i := 0; i < 5; i++ {
		from, to := "claude", "muse"
		if i%2 == 1 {
			from, to = to, from
		}
		f.send(f.draft(from, to, "request", fmt.Sprint(i)))
	}
	if _, _, _, err := f.st.SendMailboxLetter(f.ctx, f.draft("claude", "muse", "request", "6"), f.now, mbxLimits); !errors.Is(err, ErrMailboxOpenLimit) {
		t.Fatalf("open requests: %v", err)
	}
	for i := 0; i < 27; i++ { // claude has already sent three
		f.send(f.draft("claude", "muse", "notice", fmt.Sprint(i)))
	}
	extra := f.draft("claude", "muse", "notice", "extra")
	if _, _, _, err := f.st.SendMailboxLetter(f.ctx, extra, f.now, mbxLimits); !errors.Is(err, ErrMailboxRateLimit) {
		t.Fatalf("hourly rate: %v", err)
	}
	f.now = f.now.Add(time.Hour)
	f.send(extra)
}

func TestMailboxStopBlocksBothSidesAndSurvives(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	for i := 0; i < 2; i++ { // pressing stop twice is harmless
		if err := f.st.SetMailboxStopped(f.ctx, true, f.now); err != nil {
			t.Fatal(err)
		}
	}
	for _, from := range [][2]string{{"claude", "muse"}, {"muse", "claude"}} {
		if _, _, _, err := f.st.SendMailboxLetter(f.ctx, f.draft(from[0], from[1], "notice", "x"), f.now, mbxLimits); !errors.Is(err, ErrMailboxStopped) {
			t.Fatalf("%s: %v", from[0], err)
		}
		if _, _, _, err := f.st.TakeMailbox(f.ctx, from[0], f.now, mbxLimits); !errors.Is(err, ErrMailboxStopped) {
			t.Fatalf("%s take: %v", from[0], err)
		}
	}
	if err := f.reply("muse", id, "r"); !errors.Is(err, ErrMailboxStopped) {
		t.Fatalf("reply: %v", err)
	}
	if c, err := f.st.CheckMailbox(f.ctx, "claude", -1, f.now); err != nil || !c.Stopped {
		t.Fatalf("%+v %v", c, err)
	}
	if err := f.st.SetMailboxStopped(f.ctx, false, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.reply("muse", id, "r"); err != nil {
		t.Fatal(err)
	}
}

func TestMailboxCancel(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	if err := f.st.CancelMailboxLetter(f.ctx, id, f.now); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.take("muse"); found {
		t.Fatal("a cancelled letter must not be received")
	}
	if err := f.st.CancelMailboxLetter(f.ctx, id, f.now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second cancel: %v", err)
	}
}

func TestMailboxCheckAndSweepReportGaps(t *testing.T) {
	f := newMbx(t)
	f.send(f.draft("muse", "claude", "request", "a"))
	f.send(f.draft("muse", "claude", "notice", "b"))
	c, err := f.st.CheckMailbox(f.ctx, "claude", 1, f.now)
	if err != nil || c.Letters != 2 || c.BySender["muse"] != 2 || c.Cursor != 2 || c.NewEvents != 1 || c.Truncated {
		t.Fatalf("%+v %v", c, err)
	}
	f.now = f.now.Add(24 * time.Hour)
	if _, err := f.st.SettleMailbox(f.ctx, f.now, 2); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(31 * 24 * time.Hour)
	if n, err := f.st.SweepMailbox(f.ctx, f.now, 30*24*time.Hour); err != nil || n == 0 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if f.count("mbx_letters") != 0 || f.count("mbx_events") != 0 {
		t.Fatal("old rows must be gone")
	}
	if c, _ := f.st.CheckMailbox(f.ctx, "claude", 1, f.now); !c.Truncated || c.Cursor != 2 {
		t.Fatalf("a gap must be reported: %+v", c)
	}
	if c, _ := f.st.CheckMailbox(f.ctx, "claude", 2, f.now); c.Truncated {
		t.Fatalf("no gap for an up-to-date reader: %+v", c)
	}
	f.send(f.draft("muse", "claude", "notice", "c"))
	if c, _ := f.st.CheckMailbox(f.ctx, "claude", 2, f.now); c.Cursor != 3 || c.NewEvents != 1 {
		t.Fatalf("positions must not restart: %+v", c)
	}
}

func TestMailboxWritesNothingWhenIdle(t *testing.T) {
	f := newMbx(t)
	f.send(f.draft("claude", "muse", "request", "a"))
	before := f.changes()
	for i := 0; i < 5; i++ {
		f.take("claude")
		if _, err := f.st.CheckMailbox(f.ctx, "muse", 0, f.now); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.SettleMailbox(f.ctx, f.now, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.SweepMailbox(f.ctx, f.now, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if after := f.changes(); after != before {
		t.Fatalf("idle checks wrote %d rows", after-before)
	}
}

func TestMailboxAgentKeys(t *testing.T) {
	f := newMbx(t)
	k := MailboxAgentKey{KeyHash: "h1", KeyID: "i1", Agent: "muse", CreatedAt: f.now}
	if err := f.st.CreateMailboxAgentKey(f.ctx, k); err != nil {
		t.Fatal(err)
	}
	if a, err := f.st.FindMailboxAgent(f.ctx, "h1"); err != nil || a.Agent != "muse" || a.KeyID == "" {
		t.Fatalf("%q %v", a, err)
	}
	k.KeyHash, k.KeyID = "h2", "i2"
	if err := f.st.CreateMailboxAgentKey(f.ctx, k); !errors.Is(err, ErrMailboxAgentKeyTaken) {
		t.Fatalf("second key: %v", err)
	}
	if err := f.st.RevokeMailboxAgentKey(f.ctx, "i1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.FindMailboxAgent(f.ctx, "h1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked key: %v", err)
	}
	if err := f.st.CreateMailboxAgentKey(f.ctx, k); err != nil {
		t.Fatal(err)
	}
	if keys, err := f.st.ListMailboxAgentKeys(f.ctx); err != nil || len(keys) != 1 || keys[0].KeyID != "i2" {
		t.Fatalf("%+v %v", keys, err)
	}
}
