package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Read-only queries behind the timeline and the history screen.

// AttentionMark is one event as the timeline needs it.
type AttentionMark struct {
	Kind            string
	OccurredAt      time.Time
	ExpectedAt      time.Time // zero when unknown
	HumanResolvedAt time.Time // zero unless the human closed the item this event opened
}

// AttentionTimeline returns the sources that were heard from since the given time or still wait
// for the human, most recent first, and their events in order of occurrence. Each source also
// gets its last state change before that time, which tells the state at the left edge.
func (s *Store) AttentionTimeline(ctx context.Context, since time.Time, limit int) ([]AttentionSource, map[string][]AttentionMark, error) {
	ts := since.Unix()
	rows, err := s.db.QueryContext(ctx,
		`WITH src AS (
			SELECT s.*, COALESCE((SELECT MAX(p.occurred_at) FROM att_events p
			                       WHERE p.source_id = s.source_id AND p.kind <> 'info' AND p.occurred_at < ?), ?) AS from_at
			  FROM att_sources s
			 WHERE s.last_event_at >= ? OR EXISTS (
			       SELECT 1 FROM att_items i WHERE i.source_id = s.source_id AND i.resolved_at IS NULL)
			 ORDER BY s.last_event_at DESC, s.source_id LIMIT ?)
		 SELECT src.source_id, src.principal, src.label, src.state, src.state_at, src.last_event_at,
		        e.kind, e.occurred_at, e.expected_at,
		        (SELECT i.resolved_at FROM att_items i
		          WHERE i.principal = e.principal AND i.event_id = e.event_id AND i.resolution = 'human')
		   FROM src LEFT JOIN att_events e ON e.source_id = src.source_id AND e.occurred_at >= src.from_at
		  ORDER BY src.last_event_at DESC, src.source_id, e.occurred_at, e.rowid`, ts, ts, ts, limit)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	sources := make([]AttentionSource, 0)
	marks := make(map[string][]AttentionMark)
	for rows.Next() {
		var src AttentionSource
		var stateAt, lastAt int64
		var kind sql.NullString
		var occurred, expected, human sql.NullInt64
		if err := rows.Scan(&src.SourceID, &src.Principal, &src.Label, &src.State, &stateAt, &lastAt,
			&kind, &occurred, &expected, &human); err != nil {
			return nil, nil, err
		}
		if len(sources) == 0 || sources[len(sources)-1].SourceID != src.SourceID {
			if stateAt >= 0 {
				src.StateAt = time.Unix(stateAt, 0)
			}
			src.LastEventAt = time.Unix(lastAt, 0)
			sources = append(sources, src)
		}
		if !kind.Valid {
			continue
		}
		m := AttentionMark{Kind: kind.String, OccurredAt: time.Unix(occurred.Int64, 0)}
		if expected.Valid {
			m.ExpectedAt = time.Unix(expected.Int64, 0)
		}
		if human.Valid {
			m.HumanResolvedAt = time.Unix(human.Int64, 0)
		}
		marks[src.SourceID] = append(marks[src.SourceID], m)
	}
	return sources, marks, rows.Err()
}

// AttentionLogEntry is one event with what became of it.
type AttentionLogEntry struct {
	Event      AttentionEvent
	RowID      int64
	ItemID     string   // empty when the event opened no item
	Deliveries []string // "<step> <state>" in order
}

const attentionLogFrom = `, e.rowid, COALESCE(i.item_id, ''), COALESCE((
		SELECT group_concat(step || ' ' || state, ',') FROM (
			SELECT step, state FROM att_deliveries d WHERE d.item_id = i.item_id ORDER BY d.queued_at, d.rowid)), '')
	FROM att_events e
	JOIN att_sources s ON s.source_id = e.source_id
	LEFT JOIN att_items i ON i.principal = e.principal AND i.event_id = e.event_id`

func scanAttentionLogEntry(scan func(...any) error) (AttentionLogEntry, error) {
	var en AttentionLogEntry
	var deliveries string
	targets, finish := eventScan(&en.Event)
	if err := scan(append(targets, &en.RowID, &en.ItemID, &deliveries)...); err != nil {
		return AttentionLogEntry{}, err
	}
	finish()
	if deliveries != "" {
		en.Deliveries = strings.Split(deliveries, ",")
	}
	return en, nil
}

// ListAttentionEvents returns events, newest first, without bodies. To continue, pass the receive
// time and row ID of the last entry; a zero time starts from the newest.
func (s *Store) ListAttentionEvents(ctx context.Context, before time.Time, beforeRow int64, limit int) ([]AttentionLogEntry, error) {
	where, args := "", []any{}
	if !before.IsZero() {
		where, args = ` WHERE (e.received_at, e.rowid) < (?, ?)`, []any{before.Unix(), beforeRow}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+attentionEventNoBody+attentionLogFrom+where+
		` ORDER BY e.received_at DESC, e.rowid DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AttentionLogEntry, 0)
	for rows.Next() {
		en, err := scanAttentionLogEntry(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, en)
	}
	return out, rows.Err()
}

// GetAttentionEvent returns one event with its body.
func (s *Store) GetAttentionEvent(ctx context.Context, principal, eventID string) (AttentionLogEntry, error) {
	en, err := scanAttentionLogEntry(s.db.QueryRowContext(ctx, `SELECT `+attentionEventFull+attentionLogFrom+
		` WHERE e.principal = ? AND e.event_id = ?`, principal, eventID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return AttentionLogEntry{}, ErrNotFound
	}
	return en, err
}
