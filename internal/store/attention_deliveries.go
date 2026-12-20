package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// AttentionDelivery is one thing to tell the phone about an item.
type AttentionDelivery struct {
	ItemID        string
	Step          string // push | repush | clear
	State         string // queued | sent | failed | suppressed
	Attempts      int    // counted before sending, so a crash never hides a possible delivery
	QueuedAt      time.Time
	LastAttemptAt time.Time // zero before the first attempt
	LastError     string
}

// AttentionDeliveryPlan says when deliveries become due.
type AttentionDeliveryPlan struct {
	PushAfter   time.Duration // grace period since the human is needed
	RepushAfter time.Duration // one reminder for `blocked`, counted from the settled push
	ClearWithin time.Duration // items resolved longer ago are not cleared any more
}

// AttentionDeliveryLimits bounds requests over a rolling 24 hours.
type AttentionDeliveryLimits struct {
	Total    int // blocked and failed
	Low      int // done and clear, so that they leave room for the urgent ones
	Lease    time.Duration
	Postpone time.Duration // urgent deliveries over the limit wait this long
}

// PlanAttentionDeliveries queues what became due and drops queued pushes of resolved items.
// It writes nothing when nothing is due.
func (s *Store) PlanAttentionDeliveries(ctx context.Context, now time.Time, plan AttentionDeliveryPlan) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ts := now.Unix()
	for _, st := range []struct {
		q    string
		args []any
	}{
		{`UPDATE att_deliveries SET state = 'suppressed'
		   WHERE state = 'queued' AND step <> 'clear'
		     AND EXISTS (SELECT 1 FROM att_items i WHERE i.item_id = att_deliveries.item_id AND i.resolved_at IS NOT NULL)`, nil},
		{`INSERT INTO att_deliveries (item_id, step, state, queued_at)
		  SELECT i.item_id, 'push', 'queued', ? FROM att_items i
		   WHERE i.resolved_at IS NULL AND i.waiting_since <= ?
		     AND NOT EXISTS (SELECT 1 FROM att_deliveries d WHERE d.item_id = i.item_id AND d.step = 'push')`,
			[]any{ts, now.Add(-plan.PushAfter).Unix()}},
		{`INSERT INTO att_deliveries (item_id, step, state, queued_at)
		  SELECT i.item_id, 'repush', 'queued', ? FROM att_items i
		    JOIN att_deliveries p ON p.item_id = i.item_id AND p.step = 'push'
		   WHERE i.resolved_at IS NULL AND i.kind = 'blocked' AND p.state <> 'queued'
		     AND max(p.queued_at, p.last_attempt_at) <= ?
		     AND NOT EXISTS (SELECT 1 FROM att_deliveries d WHERE d.item_id = i.item_id AND d.step = 'repush')`,
			[]any{ts, now.Add(-plan.RepushAfter).Unix()}},
		// Any attempt may have reached the phone, whatever its recorded outcome. Pushes still queued
		// for these items were dropped by the first statement.
		{`INSERT INTO att_deliveries (item_id, step, state, queued_at)
		  SELECT i.item_id, 'clear', 'queued', ? FROM att_items i
		   WHERE i.resolved_at IS NOT NULL AND i.resolved_at > ?
		     AND EXISTS (SELECT 1 FROM att_deliveries d WHERE d.item_id = i.item_id AND d.attempts > 0)
		     AND NOT EXISTS (SELECT 1 FROM att_deliveries d WHERE d.item_id = i.item_id AND d.step = 'clear')`,
			[]any{ts, now.Add(-plan.ClearWithin).Unix()}},
	} {
		if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClaimAttentionDelivery takes the most urgent due delivery and counts the attempt before it is
// made. If the caller never reports back, the delivery becomes due again after the lease.
func (s *Store) ClaimAttentionDelivery(ctx context.Context, now time.Time, lim AttentionDeliveryLimits) (AttentionDelivery, bool, error) {
	none := AttentionDelivery{}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return none, false, err
	}
	defer func() { _ = tx.Rollback() }()
	ts := now.Unix()

	used := -1
	for {
		var d AttentionDelivery
		var kind string
		var open bool
		var queued int64
		err := tx.QueryRowContext(ctx,
			`SELECT d.item_id, d.step, d.attempts, d.queued_at, i.kind, i.resolved_at IS NULL
			   FROM att_deliveries d JOIN att_items i ON i.item_id = d.item_id
			  WHERE d.state = 'queued' AND d.next_attempt_at <= ?
			  ORDER BY d.step = 'clear', CASE i.kind WHEN 'blocked' THEN 1 WHEN 'failed' THEN 2 ELSE 3 END,
			           i.waiting_since, d.item_id
			  LIMIT 1`, ts).Scan(&d.ItemID, &d.Step, &d.Attempts, &queued, &kind, &open)
		if errors.Is(err, sql.ErrNoRows) {
			return none, false, tx.Commit()
		}
		if err != nil {
			return none, false, err
		}
		if used < 0 {
			if err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(SUM(attempts), 0) FROM att_deliveries WHERE last_attempt_at > ?`,
				now.Add(-24*time.Hour).Unix()).Scan(&used); err != nil {
				return none, false, err
			}
		}

		urgent := d.Step != "clear" && kind != "done"
		limit := lim.Low
		if urgent {
			limit = lim.Total
		}
		state, next, reason := "queued", int64(0), ""
		switch {
		case d.Step != "clear" && !open:
			// Resolved since the plan was made.
			state = "suppressed"
		case used < limit:
			d.State, d.QueuedAt, d.LastAttemptAt = "queued", time.Unix(queued, 0), time.Unix(ts, 0)
			d.Attempts++
			if _, err := tx.ExecContext(ctx,
				`UPDATE att_deliveries SET attempts = ?, last_attempt_at = ?, next_attempt_at = ?
				  WHERE item_id = ? AND step = ?`,
				d.Attempts, ts, now.Add(lim.Lease).Unix(), d.ItemID, d.Step); err != nil {
				return none, false, err
			}
			return d, true, tx.Commit()
		case urgent:
			next, reason = now.Add(lim.Postpone).Unix(), "daily limit reached, waiting"
		default:
			state, reason = "suppressed", "daily limit reached"
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE att_deliveries SET state = ?, next_attempt_at = ?, last_error = ? WHERE item_id = ? AND step = ?`,
			state, next, reason, d.ItemID, d.Step); err != nil {
			return none, false, err
		}
	}
}

// FinishAttentionDelivery records the outcome of a claimed attempt. State "queued" schedules
// another attempt at next.
func (s *Store) FinishAttentionDelivery(ctx context.Context, itemID, step, state string, next time.Time, lastError string) error {
	var nextAt int64
	if state == "queued" {
		nextAt = next.Unix()
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE att_deliveries SET state = ?, next_attempt_at = ?, last_error = ? WHERE item_id = ? AND step = ?`,
		state, nextAt, lastError, itemID, step)
	return err
}

// ListAttentionDeliveries returns the deliveries of one item in the order they were queued.
func (s *Store) ListAttentionDeliveries(ctx context.Context, itemID string) ([]AttentionDelivery, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT item_id, step, state, attempts, queued_at, last_attempt_at, last_error
		   FROM att_deliveries WHERE item_id = ? ORDER BY queued_at, rowid`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AttentionDelivery, 0)
	for rows.Next() {
		var d AttentionDelivery
		var queued, last int64
		if err := rows.Scan(&d.ItemID, &d.Step, &d.State, &d.Attempts, &queued, &last, &d.LastError); err != nil {
			return nil, err
		}
		d.QueuedAt = time.Unix(queued, 0)
		if last > 0 {
			d.LastAttemptAt = time.Unix(last, 0)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
