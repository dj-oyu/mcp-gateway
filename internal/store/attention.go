package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// ErrAttentionOwner is returned when a principal writes to a source that another principal owns.
var ErrAttentionOwner = errors.New("store: attention source belongs to another principal")

// attentionSchemaSQL implements docs/spec/06-attention.md §8.
const attentionSchemaSQL = `
CREATE TABLE IF NOT EXISTS att_sources (
    source_id TEXT PRIMARY KEY,
    principal TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    state_at INTEGER NOT NULL,
    last_event_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS att_events (
    principal TEXT NOT NULL,
    event_id TEXT NOT NULL,
    source_id TEXT NOT NULL REFERENCES att_sources(source_id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    needs TEXT NOT NULL DEFAULT '',
    text TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL DEFAULT '',
    content_type TEXT NOT NULL DEFAULT 'text/plain',
    ref TEXT NOT NULL DEFAULT '',
    reply_to TEXT NOT NULL DEFAULT '',
    warnings_json TEXT NOT NULL DEFAULT '[]',
    expected_at INTEGER,
    occurred_at INTEGER NOT NULL,
    received_at INTEGER NOT NULL,
    PRIMARY KEY (principal, event_id)
);
CREATE INDEX IF NOT EXISTS att_events_by_source ON att_events(source_id, occurred_at);
CREATE INDEX IF NOT EXISTS att_events_by_time ON att_events(received_at);

CREATE TABLE IF NOT EXISTS att_items (
    item_id TEXT PRIMARY KEY,
    source_id TEXT NOT NULL REFERENCES att_sources(source_id) ON DELETE CASCADE,
    principal TEXT NOT NULL,
    event_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('blocked', 'failed', 'done')),
    opened_at INTEGER NOT NULL,
    waiting_since INTEGER NOT NULL,
    resolved_at INTEGER,
    resolution TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS att_items_one_open ON att_items(source_id) WHERE resolved_at IS NULL;
CREATE INDEX IF NOT EXISTS att_items_by_event ON att_items(principal, event_id);
CREATE INDEX IF NOT EXISTS att_items_by_resolved ON att_items(resolved_at) WHERE resolved_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS att_deliveries (
    item_id TEXT NOT NULL REFERENCES att_items(item_id) ON DELETE CASCADE,
    step TEXT NOT NULL CHECK (step IN ('push', 'repush', 'clear')),
    state TEXT NOT NULL CHECK (state IN ('queued', 'sent', 'failed', 'suppressed')),
    attempts INTEGER NOT NULL DEFAULT 0,
    queued_at INTEGER NOT NULL,
    last_attempt_at INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (item_id, step)
);
CREATE INDEX IF NOT EXISTS att_deliveries_queued ON att_deliveries(next_attempt_at) WHERE state = 'queued';
CREATE INDEX IF NOT EXISTS att_deliveries_by_attempt ON att_deliveries(last_attempt_at);

CREATE TABLE IF NOT EXISTS att_tokens (
    token_hash TEXT PRIMARY KEY,
    token_id TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL CHECK (kind IN ('device', 'display')),
    name TEXT NOT NULL,
    show_text INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER,
    created_at INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS att_tokens_active_name ON att_tokens(kind, name) WHERE revoked = 0;
`

// AttentionEvent is one normalized notification. Content validation and defaults belong to the
// caller; the store only guards what the state transition depends on.
type AttentionEvent struct {
	Principal    string // authenticated sender, never the self-declared name
	EventID      string
	SourceID     string
	Label        string // display name of the source; empty keeps the current one
	Kind         string // running | blocked | failed | done | info | closed
	Needs        string
	Text         string
	Body         string
	ContentType  string
	Ref          string
	WarningsJSON string
	ExpectedAt   time.Time // zero when unknown
	OccurredAt   time.Time // zero or future values become the receive time
	ReceivedAt   time.Time // set by the store
}

// AttentionItem is one thing that needs (or needed) the human.
type AttentionItem struct {
	ItemID       string
	Kind         string
	OpenedAt     time.Time
	WaitingSince time.Time // inherited from superseded items
	ResolvedAt   time.Time // zero while unresolved
	Resolution   string    // resumed | human | superseded | closed | expired
	Event        AttentionEvent
}

// AttentionSource is one column of the timeline.
type AttentionSource struct {
	SourceID    string
	Principal   string
	Label       string
	State       string
	StateAt     time.Time
	LastEventAt time.Time
}

// AttentionResult reports what recording an event did.
type AttentionResult struct {
	Event           AttentionEvent // as stored; the first one when Duplicate
	Duplicate       bool
	Stale           bool // logged, but older than the current state
	OpenedItemID    string
	ResolvedItemIDs []string
}

// AttentionRetention controls SweepAttention.
type AttentionRetention struct {
	DoneExpiry time.Duration // unresolved `done` items close by themselves after this
	History    time.Duration // resolved items and their events are deleted after this
}

const attentionEventColumns = `e.principal, e.event_id, e.source_id, s.label, e.kind, e.needs, e.text,
	%s, e.content_type, e.ref, e.warnings_json, e.expected_at, e.occurred_at, e.received_at`

var (
	attentionEventFull   = fmt.Sprintf(attentionEventColumns, "e.body")
	attentionEventNoBody = fmt.Sprintf(attentionEventColumns, "''")
)

// eventScan returns scan targets for attentionEventColumns and a function that converts times.
func eventScan(e *AttentionEvent) ([]any, func()) {
	var expected sql.NullInt64
	var occurred, received int64
	return []any{
		&e.Principal, &e.EventID, &e.SourceID, &e.Label, &e.Kind, &e.Needs, &e.Text,
		&e.Body, &e.ContentType, &e.Ref, &e.WarningsJSON, &expected, &occurred, &received,
	}, func() {
		if expected.Valid {
			e.ExpectedAt = time.Unix(expected.Int64, 0)
		}
		e.OccurredAt = time.Unix(occurred, 0)
		e.ReceivedAt = time.Unix(received, 0)
	}
}

func opensAttention(kind string) bool {
	return kind == "blocked" || kind == "failed" || kind == "done"
}

// RecordAttentionEvent logs an event and applies it to its source in one transaction.
// A repeated (Principal, EventID) returns the first result and writes nothing.
func (s *Store) RecordAttentionEvent(ctx context.Context, ev AttentionEvent, now time.Time) (AttentionResult, error) {
	if ev.Principal == "" || ev.EventID == "" || ev.SourceID == "" {
		return AttentionResult{}, errors.New("store: attention event needs principal, event id and source id")
	}
	switch ev.Kind {
	case "running", "blocked", "failed", "done", "info", "closed":
	default:
		return AttentionResult{}, fmt.Errorf("store: unknown attention kind %q", ev.Kind)
	}
	if ev.ContentType == "" {
		ev.ContentType = "text/plain"
	}
	if ev.WarningsJSON == "" {
		ev.WarningsJSON = "[]"
	}
	ts := now.Unix()
	ev.ReceivedAt = time.Unix(ts, 0)
	// A future time would make every later event look stale.
	if ev.OccurredAt.IsZero() || ev.OccurredAt.Unix() > ts {
		ev.OccurredAt = ev.ReceivedAt
	}
	at := ev.OccurredAt.Unix()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AttentionResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var owner, label string
	var stateAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT principal, label, state_at FROM att_sources WHERE source_id = ?`, ev.SourceID,
	).Scan(&owner, &label, &stateAt)
	known := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AttentionResult{}, err
	}
	if known && owner != ev.Principal {
		return AttentionResult{}, ErrAttentionOwner
	}

	var first AttentionEvent
	targets, finish := eventScan(&first)
	err = tx.QueryRowContext(ctx, `SELECT `+attentionEventFull+`
		FROM att_events e JOIN att_sources s ON s.source_id = e.source_id
		WHERE e.principal = ? AND e.event_id = ?`, ev.Principal, ev.EventID).Scan(targets...)
	if err == nil {
		finish()
		return AttentionResult{Event: first, Duplicate: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AttentionResult{}, err
	}

	if ev.Label == "" {
		ev.Label = label
	}
	if known {
		_, err = tx.ExecContext(ctx,
			`UPDATE att_sources SET label = ?, last_event_at = ? WHERE source_id = ?`, ev.Label, ts, ev.SourceID)
	} else {
		// -1: whatever state change arrives next is newer, even after a first contact by `info`.
		stateAt = -1
		_, err = tx.ExecContext(ctx,
			`INSERT INTO att_sources (source_id, principal, label, state, state_at, last_event_at)
			 VALUES (?, ?, ?, 'running', ?, ?)`, ev.SourceID, ev.Principal, ev.Label, stateAt, ts)
	}
	if err != nil {
		return AttentionResult{}, err
	}

	var expected any
	if !ev.ExpectedAt.IsZero() {
		expected = ev.ExpectedAt.Unix()
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO att_events (principal, event_id, source_id, kind, needs, text, body, content_type,
			ref, warnings_json, expected_at, occurred_at, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.Principal, ev.EventID, ev.SourceID, ev.Kind, ev.Needs, ev.Text, ev.Body, ev.ContentType,
		ev.Ref, ev.WarningsJSON, expected, at, ts,
	); err != nil {
		return AttentionResult{}, err
	}

	res := AttentionResult{Event: ev}
	switch {
	case ev.Kind == "info":
	case at < stateAt:
		res.Stale = true
	default:
		if err := applyAttentionTx(ctx, tx, ev, &res); err != nil {
			return AttentionResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AttentionResult{}, err
	}
	return res, nil
}

// applyAttentionTx moves the source to the event's state and resolves or opens its item.
func applyAttentionTx(ctx context.Context, tx *sql.Tx, ev AttentionEvent, res *AttentionResult) error {
	ts := ev.ReceivedAt.Unix()
	if _, err := tx.ExecContext(ctx,
		`UPDATE att_sources SET state = ?, state_at = ? WHERE source_id = ?`,
		ev.Kind, ev.OccurredAt.Unix(), ev.SourceID); err != nil {
		return err
	}

	// The partial unique index guarantees at most one unresolved item per source.
	var openID, openKind string
	waitingSince := ts
	err := tx.QueryRowContext(ctx,
		`SELECT item_id, kind, waiting_since FROM att_items WHERE source_id = ? AND resolved_at IS NULL`,
		ev.SourceID).Scan(&openID, &openKind, &waitingSince)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	resolution := "superseded"
	switch ev.Kind {
	case "running":
		resolution = "resumed"
	case "closed":
		resolution = "closed"
	}
	// Closing a session must not hide a failure or a result nobody has seen.
	if openID != "" && (ev.Kind != "closed" || openKind == "blocked") {
		if _, err := tx.ExecContext(ctx,
			`UPDATE att_items SET resolved_at = ?, resolution = ? WHERE item_id = ?`,
			ts, resolution, openID); err != nil {
			return err
		}
		res.ResolvedItemIDs = []string{openID}
	}
	if !opensAttention(ev.Kind) {
		return nil
	}

	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("attention item id: %w", err)
	}
	id := hex.EncodeToString(raw[:])
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO att_items (item_id, source_id, principal, event_id, kind, opened_at, waiting_since)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, ev.SourceID, ev.Principal, ev.EventID, ev.Kind, ts, waitingSince); err != nil {
		return err
	}
	res.OpenedItemID = id
	return nil
}

// ResolveAttentionItem marks an item as handled by the human.
// It returns false without an error when the item was already resolved.
func (s *Store) ResolveAttentionItem(ctx context.Context, itemID string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE att_items SET resolved_at = ?, resolution = 'human' WHERE item_id = ? AND resolved_at IS NULL`,
		now.Unix(), itemID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	var exists int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM att_items WHERE item_id = ?`, itemID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return false, err
}

const attentionItemFrom = `
	FROM att_items i
	JOIN att_events e ON e.principal = i.principal AND e.event_id = i.event_id
	JOIN att_sources s ON s.source_id = i.source_id`

func scanAttentionItem(scan func(...any) error) (AttentionItem, error) {
	var it AttentionItem
	var opened, waiting int64
	var resolved sql.NullInt64
	targets, finish := eventScan(&it.Event)
	if err := scan(append([]any{&it.ItemID, &it.Kind, &opened, &waiting, &resolved, &it.Resolution}, targets...)...); err != nil {
		return AttentionItem{}, err
	}
	finish()
	it.OpenedAt, it.WaitingSince = time.Unix(opened, 0), time.Unix(waiting, 0)
	if resolved.Valid {
		it.ResolvedAt = time.Unix(resolved.Int64, 0)
	}
	return it, nil
}

// GetAttentionItem returns one item with the full event, resolved or not.
func (s *Store) GetAttentionItem(ctx context.Context, itemID string) (AttentionItem, error) {
	it, err := scanAttentionItem(s.db.QueryRowContext(ctx,
		`SELECT i.item_id, i.kind, i.opened_at, i.waiting_since, i.resolved_at, i.resolution, `+
			attentionEventFull+attentionItemFrom+` WHERE i.item_id = ?`, itemID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return AttentionItem{}, ErrNotFound
	}
	return it, err
}

// ListOpenAttentionItems returns what waits for the human: by priority, then longest wait first.
// Bodies are left empty; use GetAttentionItem for the full text.
func (s *Store) ListOpenAttentionItems(ctx context.Context) ([]AttentionItem, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT i.item_id, i.kind, i.opened_at, i.waiting_since, i.resolved_at, i.resolution, `+
			attentionEventNoBody+attentionItemFrom+`
		 WHERE i.resolved_at IS NULL
		 ORDER BY CASE i.kind WHEN 'blocked' THEN 1 WHEN 'failed' THEN 2 ELSE 3 END, i.waiting_since, i.item_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AttentionItem, 0)
	for rows.Next() {
		it, err := scanAttentionItem(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListAttentionSources returns every known source, most recently heard from first.
func (s *Store) ListAttentionSources(ctx context.Context) ([]AttentionSource, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_id, principal, label, state, state_at, last_event_at
		   FROM att_sources ORDER BY last_event_at DESC, source_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AttentionSource, 0)
	for rows.Next() {
		var src AttentionSource
		var stateAt, lastAt int64
		if err := rows.Scan(&src.SourceID, &src.Principal, &src.Label, &src.State, &stateAt, &lastAt); err != nil {
			return nil, err
		}
		// state_at is negative until the first state change.
		if stateAt >= 0 {
			src.StateAt = time.Unix(stateAt, 0)
		}
		src.LastEventAt = time.Unix(lastAt, 0)
		out = append(out, src)
	}
	return out, rows.Err()
}

// SweepAttention closes expired `done` items and deletes old history. Unresolved items and their
// events are always kept. Statements that match no rows leave the WAL untouched, so an idle sweep
// costs no microSD writes.
func (s *Store) SweepAttention(ctx context.Context, now time.Time, keep AttentionRetention) (int64, error) {
	ts := now.Unix()
	doneCut := now.Add(-keep.DoneExpiry).Unix()
	historyCut := now.Add(-keep.History).Unix()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var total int64
	// Order matters: items release their events, and events release their sources.
	for _, st := range []struct {
		q    string
		args []any
	}{
		{`UPDATE att_items SET resolved_at = ?, resolution = 'expired'
		   WHERE resolved_at IS NULL AND kind = 'done' AND opened_at <= ?`, []any{ts, doneCut}},
		{`DELETE FROM att_items WHERE resolved_at IS NOT NULL AND resolved_at <= ?`, []any{historyCut}},
		{`DELETE FROM att_events WHERE received_at <= ? AND NOT EXISTS (
			SELECT 1 FROM att_items i WHERE i.principal = att_events.principal AND i.event_id = att_events.event_id)`, []any{historyCut}},
		{`DELETE FROM att_sources WHERE last_event_at <= ?
			AND NOT EXISTS (SELECT 1 FROM att_events e WHERE e.source_id = att_sources.source_id)
			AND NOT EXISTS (SELECT 1 FROM att_items i WHERE i.source_id = att_sources.source_id)`, []any{historyCut}},
	} {
		res, err := tx.ExecContext(ctx, st.q, st.args...)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += n
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}
