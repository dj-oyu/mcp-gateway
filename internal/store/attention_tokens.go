package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrAttentionNameTaken is returned when an active token of the same kind already uses the name.
var ErrAttentionNameTaken = errors.New("store: attention token name is already in use")

// AttentionToken authenticates a notification device or a read-only display.
type AttentionToken struct {
	TokenHash string // SHA-256 hex; never returned by ListAttentionTokens
	TokenID   string
	Kind      string // device | display
	Name      string
	ShowText  bool      // display only: the screen may show `text`
	ExpiresAt time.Time // zero means no expiry
	CreatedAt time.Time
}

// CreateAttentionToken stores a new active token. An expired one gives up its name.
func (s *Store) CreateAttentionToken(ctx context.Context, t AttentionToken) error {
	var expires any
	if !t.ExpiresAt.IsZero() {
		expires = t.ExpiresAt.Unix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE att_tokens SET revoked = 1 WHERE kind = ? AND name = ? AND revoked = 0 AND expires_at <= ?`,
		t.Kind, t.Name, t.CreatedAt.Unix()); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO att_tokens (token_hash, token_id, kind, name, show_text, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (kind, name) WHERE revoked = 0 DO NOTHING`,
		t.TokenHash, t.TokenID, t.Kind, t.Name, t.ShowText, expires, t.CreatedAt.Unix())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAttentionNameTaken
	}
	return tx.Commit()
}

func scanAttentionToken(scan func(...any) error) (AttentionToken, error) {
	var t AttentionToken
	var expires sql.NullInt64
	var created int64
	if err := scan(&t.TokenID, &t.Kind, &t.Name, &t.ShowText, &expires, &created); err != nil {
		return AttentionToken{}, err
	}
	if expires.Valid {
		t.ExpiresAt = time.Unix(expires.Int64, 0)
	}
	t.CreatedAt = time.Unix(created, 0)
	return t, nil
}

// FindAttentionToken returns an active, unexpired token of the given kind, or ErrNotFound.
func (s *Store) FindAttentionToken(ctx context.Context, tokenHash, kind string, now time.Time) (AttentionToken, error) {
	t, err := scanAttentionToken(s.db.QueryRowContext(ctx,
		`SELECT token_id, kind, name, show_text, expires_at, created_at FROM att_tokens
		  WHERE token_hash = ? AND kind = ? AND revoked = 0 AND (expires_at IS NULL OR expires_at > ?)`,
		tokenHash, kind, now.Unix()).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return AttentionToken{}, ErrNotFound
	}
	if err != nil {
		return AttentionToken{}, err
	}
	t.TokenHash = tokenHash
	return t, nil
}

// ListAttentionTokens returns the active tokens by name, without their hashes.
func (s *Store) ListAttentionTokens(ctx context.Context) ([]AttentionToken, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT token_id, kind, name, show_text, expires_at, created_at FROM att_tokens
		  WHERE revoked = 0 ORDER BY name, kind`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AttentionToken, 0)
	for rows.Next() {
		t, err := scanAttentionToken(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAttentionToken disables one token. Its name can be issued again afterwards.
func (s *Store) RevokeAttentionToken(ctx context.Context, tokenID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE att_tokens SET revoked = 1 WHERE token_id = ? AND revoked = 0`, tokenID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}
