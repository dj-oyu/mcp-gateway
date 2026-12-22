package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// These tests assert the invariants of spec/quint/attention.qnt against SQLite.

const (
	attSrcA = "win11/codex/a"
	attSrcB = "device/printer/main"
)

var attOwner = map[string]string{attSrcA: "node", attSrcB: "device:printer"}

func openAttentionStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func attEvent(id, kind string, at int64) AttentionEvent {
	return AttentionEvent{
		Principal: "node", EventID: id, SourceID: attSrcA, Label: "m5stack-2",
		Kind: kind, Text: "text of " + id, OccurredAt: time.Unix(at, 0),
	}
}

func mustRecord(t *testing.T, st *Store, ev AttentionEvent, now int64) AttentionResult {
	t.Helper()
	res, err := st.RecordAttentionEvent(context.Background(), ev, time.Unix(now, 0))
	if err != nil {
		t.Fatalf("record %s/%s: %v", ev.EventID, ev.Kind, err)
	}
	return res
}

func openIDs(t *testing.T, st *Store) []string {
	t.Helper()
	items, err := st.ListOpenAttentionItems(context.Background())
	if err != nil {
		t.Fatalf("list open: %v", err)
	}
	ids := []string{}
	for _, it := range items {
		ids = append(ids, it.Event.EventID)
	}
	return ids
}

func wantOpen(t *testing.T, st *Store, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := openIDs(t, st); !reflect.DeepEqual(got, want) {
		t.Fatalf("open items = %v, want %v", got, want)
	}
}

func wantResolution(t *testing.T, st *Store, itemID, want string) {
	t.Helper()
	it, err := st.GetAttentionItem(context.Background(), itemID)
	if err != nil {
		t.Fatalf("get item: %v", err)
	}
	if it.Resolution != want {
		t.Fatalf("resolution = %q, want %q", it.Resolution, want)
	}
}

func TestAttention_BlockedOpensAndRunningResolves(t *testing.T) {
	st := openAttentionStore(t)
	ev := attEvent("e1", "blocked", 100)
	ev.Needs, ev.Body, ev.ContentType, ev.Ref = "decide", "long body", "text/markdown", "repo@branch"
	ev.ExpectedAt = time.Unix(900, 0)
	ev.WarningsJSON = `[{"code":"id_replaced"}]`
	res := mustRecord(t, st, ev, 100)
	if len(res.OpenedItemID) != 32 || res.Duplicate || res.Stale {
		t.Fatalf("unexpected result: %+v", res)
	}
	it, err := st.GetAttentionItem(context.Background(), res.OpenedItemID)
	if err != nil {
		t.Fatalf("get item: %v", err)
	}
	ev.ReceivedAt = time.Unix(100, 0)
	if !reflect.DeepEqual(it.Event, ev) {
		t.Fatalf("stored event differs:\n got %+v\nwant %+v", it.Event, ev)
	}
	if it.Event.Label != "m5stack-2" || it.Kind != "blocked" || !it.ResolvedAt.IsZero() {
		t.Fatalf("unexpected item: %+v", it)
	}

	res2 := mustRecord(t, st, attEvent("e2", "running", 110), 110)
	if !reflect.DeepEqual(res2.ResolvedItemIDs, []string{res.OpenedItemID}) {
		t.Fatalf("resolved = %v", res2.ResolvedItemIDs)
	}
	wantOpen(t, st)
	wantResolution(t, st, res.OpenedItemID, "resumed")
}

func TestAttention_SupersedeKeepsWaitingClock(t *testing.T) {
	st := openAttentionStore(t)
	first := mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	second := mustRecord(t, st, attEvent("e2", "blocked", 150), 150)
	wantOpen(t, st, "e2")
	wantResolution(t, st, first.OpenedItemID, "superseded")
	it, err := st.GetAttentionItem(context.Background(), second.OpenedItemID)
	if err != nil {
		t.Fatal(err)
	}
	if it.OpenedAt.Unix() != 150 || it.WaitingSince.Unix() != 100 {
		t.Fatalf("opened=%d waiting=%d, want 150/100", it.OpenedAt.Unix(), it.WaitingSince.Unix())
	}
}

func TestAttention_DuplicateReturnsFirstResultAndWritesNothing(t *testing.T) {
	st := openAttentionStore(t)
	ev := attEvent("e1", "blocked", 100)
	ev.WarningsJSON = `[{"code":"text_missing"}]`
	mustRecord(t, st, ev, 100)
	mustRecord(t, st, attEvent("e2", "running", 110), 110)

	before := totalChanges(t, st)
	again := attEvent("e1", "blocked", 100)
	res := mustRecord(t, st, again, 120)
	if !res.Duplicate || res.Event.WarningsJSON != ev.WarningsJSON || res.Event.ReceivedAt.Unix() != 100 {
		t.Fatalf("expected the first result, got %+v", res)
	}
	if after := totalChanges(t, st); after != before {
		t.Fatalf("duplicate wrote %d rows", after-before)
	}
	wantOpen(t, st)
}

func TestAttention_SameIDFromAnotherPrincipalIsDistinct(t *testing.T) {
	st := openAttentionStore(t)
	mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	other := attEvent("e1", "failed", 100)
	other.Principal, other.SourceID = attOwner[attSrcB], attSrcB
	if res := mustRecord(t, st, other, 100); res.Duplicate {
		t.Fatal("event ids must be scoped by principal")
	}
	wantOpen(t, st, "e1", "e1")
}

func TestAttention_StaleEventIsLoggedOnly(t *testing.T) {
	st := openAttentionStore(t)
	mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	res := mustRecord(t, st, attEvent("e2", "running", 90), 110)
	if !res.Stale || len(res.ResolvedItemIDs) != 0 {
		t.Fatalf("expected stale, got %+v", res)
	}
	wantOpen(t, st, "e1")
	if n := countRows(t, st, "att_events"); n != 2 {
		t.Fatalf("stale event must stay in history, events=%d", n)
	}
}

func TestAttention_FastClockDoesNotHideResume(t *testing.T) {
	st := openAttentionStore(t)
	res := mustRecord(t, st, attEvent("e1", "blocked", 5000), 100)
	if res.Event.OccurredAt.Unix() != 100 {
		t.Fatalf("future time must be clamped, got %d", res.Event.OccurredAt.Unix())
	}
	mustRecord(t, st, attEvent("e2", "running", 101), 101)
	wantOpen(t, st)
}

func TestAttention_MissingTimeUsesReceiveTime(t *testing.T) {
	st := openAttentionStore(t)
	ev := attEvent("e1", "blocked", 0)
	ev.OccurredAt = time.Time{}
	if res := mustRecord(t, st, ev, 100); res.Event.OccurredAt.Unix() != 100 {
		t.Fatalf("occurred_at = %d, want 100", res.Event.OccurredAt.Unix())
	}
}

func TestAttention_InfoNeverTouchesItems(t *testing.T) {
	st := openAttentionStore(t)
	// First contact by info must not make an older state change look stale.
	mustRecord(t, st, attEvent("e1", "info", 100), 100)
	wantOpen(t, st)
	mustRecord(t, st, attEvent("e2", "blocked", 99), 101)
	mustRecord(t, st, attEvent("e3", "info", 102), 102)
	wantOpen(t, st, "e2")
	src, err := st.ListAttentionSources(context.Background())
	if err != nil || len(src) != 1 {
		t.Fatalf("sources=%v err=%v", src, err)
	}
	if src[0].State != "blocked" || src[0].LastEventAt.Unix() != 102 {
		t.Fatalf("unexpected source: %+v", src[0])
	}
}

func TestAttention_CloseKeepsUnseenResult(t *testing.T) {
	for kind, stays := range map[string]bool{"done": true, "failed": true, "blocked": false} {
		st := openAttentionStore(t)
		mustRecord(t, st, attEvent("e1", kind, 100), 100)
		mustRecord(t, st, attEvent("e2", "closed", 101), 101)
		if got := len(openIDs(t, st)) == 1; got != stays {
			t.Fatalf("%s: still open after close = %v, want %v", kind, got, stays)
		}
	}
}

func TestAttention_ForeignPrincipalIsRejected(t *testing.T) {
	st := openAttentionStore(t)
	mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	ev := attEvent("e2", "running", 101)
	ev.Principal = "device:printer"
	_, err := st.RecordAttentionEvent(context.Background(), ev, time.Unix(101, 0))
	if !errors.Is(err, ErrAttentionOwner) {
		t.Fatalf("err = %v, want ErrAttentionOwner", err)
	}
	wantOpen(t, st, "e1")
	if n := countRows(t, st, "att_events"); n != 1 {
		t.Fatalf("rejected event was stored, events=%d", n)
	}
}

func TestAttention_RejectsUnknownKindAndMissingIdentity(t *testing.T) {
	st := openAttentionStore(t)
	for name, mutate := range map[string]func(*AttentionEvent){
		"kind":      func(e *AttentionEvent) { e.Kind = "urgent" },
		"id":        func(e *AttentionEvent) { e.EventID = "" },
		"source":    func(e *AttentionEvent) { e.SourceID = "" },
		"principal": func(e *AttentionEvent) { e.Principal = "" },
	} {
		ev := attEvent("e1", "blocked", 100)
		mutate(&ev)
		if _, err := st.RecordAttentionEvent(context.Background(), ev, time.Unix(100, 0)); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
	if n := countRows(t, st, "att_sources"); n != 0 {
		t.Fatalf("rejected events left %d sources", n)
	}
}

func TestAttention_HumanResolve(t *testing.T) {
	ctx := context.Background()
	st := openAttentionStore(t)
	res := mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	changed, err := st.ResolveAttentionItem(ctx, res.OpenedItemID, time.Unix(110, 0))
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	wantOpen(t, st)
	wantResolution(t, st, res.OpenedItemID, "human")
	// Two screens pressing the button at once is not an error.
	changed, err = st.ResolveAttentionItem(ctx, res.OpenedItemID, time.Unix(120, 0))
	if err != nil || changed {
		t.Fatalf("second resolve: changed=%v err=%v", changed, err)
	}
	if _, err := st.ResolveAttentionItem(ctx, "missing", time.Unix(120, 0)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestAttention_OpenListOrder(t *testing.T) {
	st := openAttentionStore(t)
	for i, kind := range []string{"done", "blocked", "failed", "blocked"} {
		ev := attEvent(fmt.Sprintf("e%d", i), kind, int64(100+i))
		ev.SourceID = fmt.Sprintf("win11/codex/%d", i)
		ev.Body = "must not be listed"
		mustRecord(t, st, ev, int64(100+i))
	}
	wantOpen(t, st, "e1", "e3", "e2", "e0")
	items, _ := st.ListOpenAttentionItems(context.Background())
	for _, it := range items {
		if it.Event.Body != "" {
			t.Fatal("the list must not carry bodies")
		}
	}
}

func TestAttention_SweepExpiresDoneAndKeepsUnresolved(t *testing.T) {
	ctx := context.Background()
	st := openAttentionStore(t)
	policy := AttentionRetention{DoneExpiry: 72 * time.Hour, History: 90 * 24 * time.Hour}
	start := time.Unix(1_000_000, 0)

	blocked := attEvent("old-blocked", "blocked", start.Unix())
	mustRecord(t, st, blocked, start.Unix())
	done := attEvent("done", "done", start.Unix())
	done.Principal, done.SourceID = attOwner[attSrcB], attSrcB
	doneRes := mustRecord(t, st, done, start.Unix())

	if n, err := st.SweepAttention(ctx, start.Add(72*time.Hour-time.Second), policy); err != nil || n != 0 {
		t.Fatalf("early sweep: n=%d err=%v", n, err)
	}
	if n, err := st.SweepAttention(ctx, start.Add(72*time.Hour), policy); err != nil || n != 1 {
		t.Fatalf("expiry sweep: n=%d err=%v", n, err)
	}
	wantResolution(t, st, doneRes.OpenedItemID, "expired")

	// Far past retention: the resolved item, its event and its source go; the unresolved one stays whole.
	late := start.Add(200 * 24 * time.Hour)
	if _, err := st.SweepAttention(ctx, late, policy); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, st, "old-blocked")
	for table, want := range map[string]int{"att_items": 1, "att_events": 1, "att_sources": 1} {
		if n := countRows(t, st, table); n != want {
			t.Fatalf("%s = %d rows, want %d", table, n, want)
		}
	}
}

func TestAttention_IdleSweepAndDuplicateNeverTouchTheWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	walSize := func() int64 {
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	empty := walSize()
	mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	before := walSize()
	if before <= empty {
		t.Fatalf("a real write must grow the WAL: %d -> %d", empty, before)
	}
	mustRecord(t, st, attEvent("e1", "blocked", 100), 101)
	policy := AttentionRetention{DoneExpiry: time.Hour, History: time.Hour}
	if n, err := st.SweepAttention(context.Background(), time.Unix(200, 0), policy); err != nil || n != 0 {
		t.Fatalf("idle sweep: n=%d err=%v", n, err)
	}
	if after := walSize(); after != before {
		t.Fatalf("idle work wrote %d bytes to the WAL", after-before)
	}
}

func TestAttention_IdleDeliveryWorkerNeverTouchesTheWAL(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	mustRecord(t, st, attEvent("e1", "failed", 100), 100)
	plan := AttentionDeliveryPlan{PushAfter: time.Minute, RepushAfter: time.Hour, ClearWithin: time.Hour}
	limits := AttentionDeliveryLimits{Total: 10, Low: 5, Lease: time.Minute, Postpone: time.Minute}
	claim := func(now int64) bool {
		if err := st.PlanAttentionDeliveries(ctx, time.Unix(now, 0), plan); err != nil {
			t.Fatal(err)
		}
		_, ok, err := st.ClaimAttentionDelivery(ctx, time.Unix(now, 0), limits)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !claim(200) {
		t.Fatal("the push must be due")
	}
	wal := func() int64 {
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	before := wal()
	for now := int64(201); now < 250; now++ {
		if claim(now) {
			t.Fatal("a leased delivery must not be claimed twice")
		}
	}
	if after := wal(); after != before {
		t.Fatalf("idle polling wrote %d bytes", after-before)
	}
	if !claim(260) {
		t.Fatal("after a crash the lease must run out")
	}
}

func TestAttention_DeliveryPlanningAndClaiming(t *testing.T) {
	ctx := context.Background()
	plan := AttentionDeliveryPlan{PushAfter: 0, RepushAfter: 30 * time.Minute, ClearWithin: time.Hour}
	roomy := AttentionDeliveryLimits{Total: 10, Low: 10, Lease: time.Minute, Postpone: time.Minute}
	full := AttentionDeliveryLimits{Lease: time.Minute, Postpone: time.Minute}
	setup := func(t *testing.T) (st *Store, planAt func(int64), claim func(int64, AttentionDeliveryLimits) string) {
		st = openAttentionStore(t)
		planAt = func(now int64) {
			t.Helper()
			if err := st.PlanAttentionDeliveries(ctx, time.Unix(now, 0), plan); err != nil {
				t.Fatal(err)
			}
		}
		claim = func(now int64, lim AttentionDeliveryLimits) string {
			t.Helper()
			d, ok, err := st.ClaimAttentionDelivery(ctx, time.Unix(now, 0), lim)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				return ""
			}
			if err := st.FinishAttentionDelivery(ctx, d.ItemID, d.Step, "sent", time.Time{}, ""); err != nil {
				t.Fatal(err)
			}
			return d.Step
		}
		return st, planAt, claim
	}

	t.Run("resolved between plan and claim", func(t *testing.T) {
		st, planAt, claim := setup(t)
		mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
		planAt(100)
		mustRecord(t, st, attEvent("e2", "running", 101), 101)
		if got := claim(101, roomy); got != "" {
			t.Fatalf("claimed %q for a resolved item", got)
		}
		// Nothing was ever sent, so there is nothing to clear either.
		planAt(102)
		if got := claim(102, roomy); got != "" {
			t.Fatalf("claimed %q although the phone never rang", got)
		}
	})
	t.Run("no reminder before the first push", func(t *testing.T) {
		st, planAt, claim := setup(t)
		mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
		planAt(100)
		if got := claim(100, full); got != "" {
			t.Fatalf("claimed %q over the limit", got)
		}
		planAt(100 + 3600)
		if got := claim(100+3600, roomy); got != "push" {
			t.Fatalf("claimed %q, want the postponed push", got)
		}
		planAt(100 + 3601)
		if got := claim(100+3601, roomy); got != "" {
			t.Fatalf("claimed %q right after the push", got)
		}
	})
	t.Run("a waiting retry is settled before the clear", func(t *testing.T) {
		st, planAt, _ := setup(t)
		item := mustRecord(t, st, attEvent("e1", "blocked", 100), 100).OpenedItemID
		planAt(100)
		if _, ok, err := st.ClaimAttentionDelivery(ctx, time.Unix(100, 0), roomy); err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		if err := st.FinishAttentionDelivery(ctx, item, "push", "queued", time.Unix(1000, 0), "HTTP 500"); err != nil {
			t.Fatal(err)
		}
		mustRecord(t, st, attEvent("e2", "running", 101), 101)
		planAt(101)
		list, err := st.ListAttentionDeliveries(ctx, item)
		if err != nil || len(list) != 2 || list[0].State != "suppressed" || list[1].Step != "clear" {
			t.Fatalf("deliveries = %+v err=%v", list, err)
		}
	})
	t.Run("old items are not cleared", func(t *testing.T) {
		st, planAt, claim := setup(t)
		mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
		planAt(100)
		claim(100, roomy)
		mustRecord(t, st, attEvent("e2", "running", 101), 101)
		planAt(101 + 3600)
		if got := claim(101+3600, roomy); got != "" {
			t.Fatalf("claimed %q an hour after the answer", got)
		}
	})
	t.Run("pushes go before clears", func(t *testing.T) {
		st, planAt, claim := setup(t)
		mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
		planAt(100)
		claim(100, roomy)
		mustRecord(t, st, attEvent("e2", "done", 101), 101)
		planAt(101)
		if a, b := claim(101, roomy), claim(101, roomy); a != "push" || b != "clear" {
			t.Fatalf("order = %q, %q", a, b)
		}
	})
}

func TestAttention_TimelineQuery(t *testing.T) {
	st := openAttentionStore(t)
	ctx := context.Background()
	rec := func(source, id, kind string, at int64) AttentionResult {
		ev := attEvent(id, kind, at)
		ev.SourceID = source
		return mustRecord(t, st, ev, at)
	}
	rec("n/c/old", "o1", "done", 100) // unread, so still relevant
	gone := rec("n/c/gone", "g1", "done", 110).OpenedItemID
	if _, err := st.ResolveAttentionItem(ctx, gone, time.Unix(120, 0)); err != nil {
		t.Fatal(err)
	}
	rec("n/c/live", "l1", "blocked", 130)
	rec("n/c/live", "l2", "running", 200)
	rec("n/c/live", "l3", "info", 300)
	seen := rec("n/c/live", "l4", "blocked", 600).OpenedItemID
	if _, err := st.ResolveAttentionItem(ctx, seen, time.Unix(650, 0)); err != nil {
		t.Fatal(err)
	}
	rec("n/c/live", "l5", "info", 700)
	rec("n/c/agent", "a1", "blocked", 510)
	rec("n/c/agent", "a2", "running", 520) // closed by the agent, not by the human

	sources, marks, err := st.AttentionTimeline(ctx, time.Unix(500, 0), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 3 || sources[0].SourceID != "n/c/live" || sources[1].SourceID != "n/c/agent" || sources[2].SourceID != "n/c/old" {
		t.Fatalf("sources = %+v", sources)
	}
	// The state at the left edge comes from the last change before the window.
	var got string
	for _, m := range marks["n/c/live"] {
		got += fmt.Sprintf("%s@%d ", m.Kind, m.OccurredAt.Unix())
		if want := m.Kind == "blocked"; want != (m.HumanResolvedAt.Unix() == 650) {
			t.Fatalf("mark = %+v", m)
		}
	}
	if got != "running@200 info@300 blocked@600 info@700 " || len(marks["n/c/old"]) != 1 || len(marks) != 3 || !marks["n/c/agent"][0].HumanResolvedAt.IsZero() {
		t.Fatalf("marks = %s / %+v", got, marks)
	}
	if sources, marks, err = st.AttentionTimeline(ctx, time.Unix(500, 0), 1); err != nil || len(sources) != 1 || len(marks) != 1 {
		t.Fatalf("limit: %d %d %v", len(sources), len(marks), err)
	}
}

func TestAttention_DatabaseRefusesSecondOpenItem(t *testing.T) {
	st := openAttentionStore(t)
	mustRecord(t, st, attEvent("e1", "blocked", 100), 100)
	_, err := st.db.Exec(`INSERT INTO att_items (item_id, source_id, principal, event_id, kind, opened_at, waiting_since)
		VALUES ('second', ?, 'node', 'e1', 'done', 100, 100)`, attSrcA)
	if err == nil {
		t.Fatal("the schema must refuse a second unresolved item for one source")
	}
}

// --- Randomized check of the Quint invariants ---

type attItemRow struct {
	source, principal, event, kind, resolution string
	waiting                                    int64
	open                                       bool
}
type attSourceRow struct {
	state string
	at    int64
}
type attSnapshot struct {
	items   map[string]attItemRow
	sources map[string]attSourceRow
	events  map[string]string
}

func snapshotAttention(t *testing.T, st *Store) attSnapshot {
	t.Helper()
	snap := attSnapshot{map[string]attItemRow{}, map[string]attSourceRow{}, map[string]string{}}
	query := func(q string, scan func(func(...any) error) error) {
		rows, err := st.db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows.Scan); err != nil {
				t.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	query(`SELECT item_id, source_id, principal, event_id, kind, resolution, waiting_since, resolved_at IS NULL FROM att_items`,
		func(scan func(...any) error) error {
			var id string
			var r attItemRow
			err := scan(&id, &r.source, &r.principal, &r.event, &r.kind, &r.resolution, &r.waiting, &r.open)
			snap.items[id] = r
			return err
		})
	query(`SELECT source_id, state, state_at FROM att_sources`, func(scan func(...any) error) error {
		var id string
		var r attSourceRow
		err := scan(&id, &r.state, &r.at)
		snap.sources[id] = r
		return err
	})
	query(`SELECT principal || '|' || event_id, kind FROM att_events`, func(scan func(...any) error) error {
		var id, kind string
		err := scan(&id, &kind)
		snap.events[id] = kind
		return err
	})
	return snap
}

func openOf(s attSnapshot, source string) []attItemRow {
	var out []attItemRow
	for _, it := range s.items {
		if it.open && it.source == source {
			out = append(out, it)
		}
	}
	return out
}

func TestAttention_RandomSequencesKeepInvariants(t *testing.T) {
	ctx := context.Background()
	kinds := []string{"running", "blocked", "failed", "done", "info", "closed"}
	sources := []string{attSrcA, attSrcB}
	policy := AttentionRetention{DoneExpiry: 3 * time.Second, History: 6 * time.Second}
	seen := map[string]int{}

	for seed := int64(0); seed < 150; seed++ {
		rng := rand.New(rand.NewSource(seed))
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		now := int64(1000)
		resolved := map[string]bool{}
		prev := snapshotAttention(t, st)

		for step := 0; step < 60; step++ {
			fail := func(inv string, args ...any) {
				t.Helper()
				t.Fatalf("seed %d step %d: %s violated %v", seed, step, inv, args)
			}
			var ev AttentionEvent
			var res AttentionResult
			var recErr error
			act := rng.Intn(10)
			switch {
			case act < 6:
				src := sources[rng.Intn(2)]
				ev = AttentionEvent{
					Principal: attOwner[src], EventID: fmt.Sprintf("id%d", rng.Intn(40)), SourceID: src,
					Kind: kinds[rng.Intn(len(kinds))], OccurredAt: time.Unix(now+int64(rng.Intn(5))-2, 0),
				}
				if rng.Intn(10) == 0 {
					ev.Principal = "intruder"
				}
				res, recErr = st.RecordAttentionEvent(ctx, ev, time.Unix(now, 0))
				if recErr != nil && !errors.Is(recErr, ErrAttentionOwner) {
					t.Fatal(recErr)
				}
			case act == 6:
				for id, it := range prev.items {
					if it.open {
						if _, err := st.ResolveAttentionItem(ctx, id, time.Unix(now, 0)); err != nil {
							t.Fatal(err)
						}
						break
					}
				}
			case act == 7:
				if _, err := st.SweepAttention(ctx, time.Unix(now, 0), policy); err != nil {
					t.Fatal(err)
				}
			default:
				now++
			}
			cur := snapshotAttention(t, st)

			for _, s := range sources {
				open := openOf(cur, s)
				if len(open) > 1 {
					fail("atMostOneOpenItemPerSource")
				}
				if cur.sources[s].state == "running" && len(open) > 0 {
					fail("runningSourceHasNoOpenItem")
				}
				if cur.sources[s].at > now {
					fail("stateNeverFromFuture")
				}
				if before := openOf(prev, s); len(before) == 1 && len(open) == 1 && before[0].waiting != open[0].waiting {
					fail("supersedeKeepsWaitingClock")
				}
			}
			for id, it := range cur.items {
				if !it.open {
					resolved[id] = true
					seen[it.resolution]++
					if it.resolution == "expired" && it.kind != "done" {
						fail("onlyOwnerOrHumanResolves")
					}
				}
				if _, ok := cur.events[it.principal+"|"+it.event]; !ok {
					fail("unresolvedNeverSilentlyLost: event", id)
				}
			}
			for id := range prev.items {
				if _, ok := cur.items[id]; !ok && !resolved[id] {
					fail("unresolvedNeverSilentlyLost", id)
				}
			}
			if ev.Kind != "" {
				_, known := prev.sources[ev.SourceID]
				_, dup := prev.events[ev.Principal+"|"+ev.EventID]
				switch {
				case recErr != nil:
					seen["rejected"]++
					if !known || !reflect.DeepEqual(prev, cur) {
						fail("onlyOwnerOrHumanResolves: rejected event changed state")
					}
				case ev.Principal == "intruder":
					// Only possible as the first contact; ownership is then the intruder's.
					if known {
						fail("onlyOwnerOrHumanResolves")
					}
					step = 60 // ownership differs from attOwner from here on
				case dup:
					seen["duplicate"]++
					if !res.Duplicate || !reflect.DeepEqual(prev, cur) {
						fail("duplicateEventIsIdempotent")
					}
				case ev.Kind == "info":
					if !reflect.DeepEqual(prev.items, cur.items) {
						fail("infoNeverTouchesItems")
					}
				case known && ev.OccurredAt.Unix() < prev.sources[ev.SourceID].at:
					seen["stale"]++
					if !res.Stale || !reflect.DeepEqual(prev.items, cur.items) || !reflect.DeepEqual(prev.sources, cur.sources) {
						fail("staleEventNeverChangesState")
					}
				default:
					if cur.sources[ev.SourceID].state != ev.Kind {
						fail("fresh event must set the state", ev.Kind)
					}
					isOpening := ev.Kind == "blocked" || ev.Kind == "failed" || ev.Kind == "done"
					if isOpening != (res.OpenedItemID != "") {
						fail("opening kinds open an item", ev.Kind)
					}
					if ev.Kind == "closed" {
						for id, it := range prev.items {
							if it.kind != "blocked" && cur.items[id] != it {
								fail("closeKeepsUnseenResult")
							}
						}
					}
				}
			}
			prev = cur
		}
		_ = st.Close()
	}
	for _, path := range []string{"resumed", "human", "superseded", "closed", "expired", "duplicate", "stale", "rejected"} {
		if seen[path] == 0 {
			t.Errorf("random runs never reached %q", path)
		}
	}
}

func totalChanges(t *testing.T, st *Store) int64 {
	t.Helper()
	var n int64
	if err := st.db.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func countRows(t *testing.T, st *Store, table string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAttention_Tokens(t *testing.T) {
	ctx := context.Background()
	st := openAttentionStore(t)
	now := time.Unix(1000, 0)
	tok := AttentionToken{TokenHash: "h1", TokenID: "t1", Kind: "device", Name: "printer", CreatedAt: now}
	if err := st.CreateAttentionToken(ctx, tok); err != nil {
		t.Fatal(err)
	}
	got, err := st.FindAttentionToken(ctx, "h1", "device", now)
	if err != nil || !reflect.DeepEqual(got, tok) {
		t.Fatalf("got %+v err=%v", got, err)
	}
	for _, c := range []struct{ hash, kind string }{{"h1", "display"}, {"nope", "device"}} {
		if _, err := st.FindAttentionToken(ctx, c.hash, c.kind, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%v: err = %v, want ErrNotFound", c, err)
		}
	}

	dup := tok
	dup.TokenHash, dup.TokenID = "h2", "t2"
	if err := st.CreateAttentionToken(ctx, dup); !errors.Is(err, ErrAttentionNameTaken) {
		t.Fatalf("second active name: err = %v", err)
	}
	if err := st.RevokeAttentionToken(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FindAttentionToken(ctx, "h1", "device", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked token still works: %v", err)
	}
	// A reissued token takes over the same device name.
	if err := st.CreateAttentionToken(ctx, dup); err != nil {
		t.Fatalf("reissue: %v", err)
	}
	if err := st.RevokeAttentionToken(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke missing: %v", err)
	}

	screen := AttentionToken{TokenHash: "h3", TokenID: "t3", Kind: "display", Name: "desk", ShowText: true,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := st.CreateAttentionToken(ctx, screen); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FindAttentionToken(ctx, "h3", "display", now); err != nil {
		t.Fatalf("display token: %v", err)
	}
	if _, err := st.FindAttentionToken(ctx, "h3", "device", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a read-only display must not be able to send: %v", err)
	}
	if _, err := st.FindAttentionToken(ctx, "h3", "display", now.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired token still works: %v", err)
	}
	list, err := st.ListAttentionTokens(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "desk" || !list[0].ShowText || list[1].TokenID != "t2" {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	for _, l := range list {
		if l.TokenHash != "" {
			t.Fatal("listing must not expose hashes")
		}
	}
}
