package store

import (
	"errors"
	"testing"
	"time"
)

func (f *mbxFixture) ask(agent, id, body string) (MailboxEvent, bool, error) {
	_, ev, created, err := f.st.AskMailboxSender(f.ctx, agent, id, body, f.now.Add(24*time.Hour), f.now, mbxLimits)
	return ev, created, err
}

func (f *mbxFixture) answer(agent, id, body string) (MailboxEvent, bool, error) {
	_, ev, created, err := f.st.AnswerMailboxQuestion(f.ctx, agent, id, body, f.now.Add(24*time.Hour), f.now, mbxLimits)
	return ev, created, err
}

func (f *mbxFixture) want(id, state string) MailboxLetter {
	f.Helper()
	l, err := f.st.GetMailboxLetter(f.ctx, "", id)
	if err != nil || l.TaskState() != state {
		f.Fatalf("task state = %q %v, want %q (%+v)", l.TaskState(), err, state, l)
	}
	return l
}

func TestMailboxQuestionKeepsTheTaskOpen(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "send it")).LetterID
	f.want(id, "SUBMITTED")
	if _, _, err := f.ask("muse", id, "may I?"); !errors.Is(err, ErrMailboxNotReceived) {
		t.Fatalf("a question about an unread letter: %v", err)
	}
	f.take("muse")
	f.want(id, "WORKING")
	if _, _, err := f.answer("claude", id, "yes"); !errors.Is(err, ErrMailboxNotAsking) {
		t.Fatalf("an answer without a question: %v", err)
	}
	first, created, err := f.ask("muse", id, "may I?")
	if err != nil || !created || first.Recipient != "claude" || first.Kind != "question" {
		t.Fatalf("%+v %v %v", first, created, err)
	}
	if _, created, err := f.ask("muse", id, "may I?"); err != nil || created {
		t.Fatalf("the same question again: created=%v %v", created, err)
	}
	f.want(id, "INPUT_REQUIRED")

	// It waits for a human, so the lease does not run out.
	f.now = f.now.Add(5 * time.Hour)
	if c, err := f.st.CheckMailbox(f.ctx, "claude", 0, f.now); err != nil || c.Replies != 1 || c.BySender["muse"] != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	l, found, gone := f.take("claude")
	if !found || l.LetterID != id || len(gone) != 0 || l.lastMessage().Body != "may I?" || l.UnreadNews() {
		t.Fatalf("claude got %+v %v", l, found)
	}
	if _, found, _ := f.take("claude"); found {
		t.Fatal("a question that was read came again")
	}
	if _, _, err := f.answer("muse", id, "yes"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the asker answered itself: %v", err)
	}
	ev, created, err := f.answer("claude", id, "yes")
	if err != nil || !created || ev.Recipient != "muse" || ev.Kind != "answer" || ev.EventID == id+"/letter.received" {
		t.Fatalf("%+v %v %v", ev, created, err)
	}
	if _, created, err := f.answer("claude", id, "yes"); err != nil || created {
		t.Fatalf("the same answer again: created=%v %v", created, err)
	}
	f.want(id, "WORKING") // for the sender it is the same work
	if err := f.reply("muse", id, "sent"); !errors.Is(err, ErrMailboxNotReceived) {
		t.Fatalf("a reply before the answer was read: %v", err)
	}
	if l, found, _ := f.take("muse"); !found || len(l.Messages) != 2 || l.lastMessage().Body != "yes" {
		t.Fatalf("muse got %+v %v", l, found)
	}
	if err := f.reply("muse", id, "sent"); err != nil {
		t.Fatal(err)
	}
	if n := f.count("mbx_events"); n != 4 {
		t.Fatalf("%d events, want letter, question, answer, reply", n)
	}
}

func TestMailboxUnansweredQuestionExpires(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	f.now = f.now.Add(10 * time.Minute)
	if _, _, err := f.ask("muse", id, "?"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(24*time.Hour - time.Second)
	f.want(id, "INPUT_REQUIRED")
	f.now = f.now.Add(time.Second)
	if _, _, err := f.answer("claude", id, "late"); !errors.Is(err, ErrMailboxClosed) {
		t.Fatalf("a late answer: %v", err)
	}
	if gone, err := f.st.SettleMailbox(f.ctx, f.now, 2); err != nil || len(gone) != 0 {
		t.Fatalf("nobody abandoned it: %+v %v", gone, err)
	}
	if l := f.want(id, "FAILED"); l.State != "expired" || l.Returns != 0 {
		t.Fatalf("%+v", l)
	}
}

func TestMailboxProgressKeepsTheLeaseAndWakesNobody(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	for _, note := range []string{"started", "half"} {
		f.now = f.now.Add(14 * time.Minute)
		if _, created, err := f.st.NoteMailboxProgress(f.ctx, "muse", id, note, f.now, mbxLimits); err != nil || !created {
			t.Fatal(created, err)
		}
	}
	f.now = f.now.Add(14 * time.Minute)
	if _, found, _ := f.take("muse"); found {
		t.Fatal("the lease ran out in spite of the progress")
	}
	if l := f.want(id, "WORKING"); len(l.Messages) != 2 || f.count("mbx_events") != 1 {
		t.Fatalf("%+v", l)
	}
	if _, found, _ := f.take("claude"); found {
		t.Fatal("progress is not news")
	}
	if _, _, err := f.st.NoteMailboxProgress(f.ctx, "claude", id, "x", f.now, mbxLimits); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the sender reported progress: %v", err)
	}
	if err := f.reply("muse", id, "done"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.NoteMailboxProgress(f.ctx, "muse", id, "x", f.now, mbxLimits); !errors.Is(err, ErrMailboxReplied) {
		t.Fatalf("progress after the end: %v", err)
	}
	if _, err := f.st.SweepMailbox(f.ctx, f.now.Add(48*time.Hour), time.Hour); err != nil || f.count("mbx_messages") != 0 {
		t.Fatalf("messages outlived their letter: %v", err)
	}
}

func TestMailboxQuestionsCountAgainstTheConversation(t *testing.T) {
	f := newMbx(t)
	id := f.send(f.draft("claude", "muse", "request", "a")).LetterID
	f.take("muse")
	for _, q := range []string{"1", "2"} { // request + reply + 2 × (question + answer) = 6
		if _, _, err := f.ask("muse", id, q); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.answer("claude", id, "a"+q); err != nil {
			t.Fatal(err)
		}
		f.take("muse")
	}
	if _, _, err := f.ask("muse", id, "3"); !errors.Is(err, ErrMailboxHopLimit) {
		t.Fatalf("one question too many: %v", err)
	}
	if err := f.reply("muse", id, "enough"); err != nil {
		t.Fatalf("the final reply must always have its place: %v", err)
	}
}
