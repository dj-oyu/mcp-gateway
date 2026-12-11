package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// KVEntry is a generic namespaced JSON key-value record shared across MCP servers.
type KVEntry struct {
	Namespace string          `json:"namespace"`
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	UpdatedBy string          `json:"updated_by,omitempty"`
	UpdatedAt int64           `json:"updated_at"`
	CreatedAt int64           `json:"created_at"`
}

// KVUpsertItem is a single item inside a batch upsert request.
type KVUpsertItem struct {
	Key   string
	Value json.RawMessage
}

// PutKV upserts one key inside a namespace.
func (s *Store) PutKV(
	ctx context.Context,
	namespace, key string,
	value json.RawMessage,
	updatedBy string,
	now time.Time,
) (KVEntry, error) {
	ts := now.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return KVEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	entry, err := upsertKVTx(ctx, tx, namespace, key, value, updatedBy, ts)
	if err != nil {
		return KVEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return KVEntry{}, err
	}
	return entry, nil
}

// PutKVBatch atomically upserts multiple keys in one namespace.
func (s *Store) PutKVBatch(
	ctx context.Context,
	namespace string,
	items []KVUpsertItem,
	updatedBy string,
	now time.Time,
) ([]KVEntry, error) {
	ts := now.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	updated := make([]KVEntry, 0, len(items))
	for _, item := range items {
		entry, err := upsertKVTx(ctx, tx, namespace, item.Key, item.Value, updatedBy, ts)
		if err != nil {
			return nil, err
		}
		updated = append(updated, entry)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

func upsertKVTx(
	ctx context.Context,
	tx *sql.Tx,
	namespace, key string,
	value json.RawMessage,
	updatedBy string,
	ts int64,
) (KVEntry, error) {
	var createdAt int64
	err := tx.QueryRowContext(
		ctx,
		`SELECT created_at FROM shared_kv WHERE namespace = ? AND key = ?`,
		namespace, key,
	).Scan(&createdAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return KVEntry{}, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		createdAt = ts
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO shared_kv (namespace, key, value_json, updated_by, updated_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			namespace, key, string(value), updatedBy, ts, ts,
		); err != nil {
			return KVEntry{}, err
		}
	} else {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE shared_kv
			    SET value_json = ?, updated_by = ?, updated_at = ?
			  WHERE namespace = ? AND key = ?`,
			string(value), updatedBy, ts, namespace, key,
		); err != nil {
			return KVEntry{}, err
		}
	}
	return KVEntry{
		Namespace: namespace,
		Key:       key,
		Value:     append(json.RawMessage(nil), value...),
		UpdatedBy: updatedBy,
		UpdatedAt: ts,
		CreatedAt: createdAt,
	}, nil
}

// GetKV fetches one key in a namespace.
func (s *Store) GetKV(ctx context.Context, namespace, key string) (KVEntry, error) {
	var e KVEntry
	var raw string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT namespace, key, value_json, updated_by, updated_at, created_at
		   FROM shared_kv
		  WHERE namespace = ? AND key = ?`,
		namespace, key,
	).Scan(&e.Namespace, &e.Key, &raw, &e.UpdatedBy, &e.UpdatedAt, &e.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return KVEntry{}, ErrNotFound
	}
	if err != nil {
		return KVEntry{}, err
	}
	e.Value = json.RawMessage(raw)
	return e, nil
}

// ListKV returns all entries in a namespace (optionally filtered by key prefix), ordered by key.
func (s *Store) ListKV(ctx context.Context, namespace, prefix string) ([]KVEntry, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT namespace, key, value_json, updated_by, updated_at, created_at
		   FROM shared_kv
		  WHERE namespace = ?
		  ORDER BY key ASC`,
		namespace,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]KVEntry, 0)
	for rows.Next() {
		var e KVEntry
		var raw string
		if err := rows.Scan(&e.Namespace, &e.Key, &raw, &e.UpdatedBy, &e.UpdatedAt, &e.CreatedAt); err != nil {
			return nil, err
		}
		if prefix != "" && !strings.HasPrefix(e.Key, prefix) {
			continue
		}
		e.Value = json.RawMessage(raw)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteKV removes one key in a namespace.
func (s *Store) DeleteKV(ctx context.Context, namespace, key string) error {
	res, err := s.db.ExecContext(
		ctx,
		`DELETE FROM shared_kv WHERE namespace = ? AND key = ?`,
		namespace, key,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
