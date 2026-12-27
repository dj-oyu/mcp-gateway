package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound    = errors.New("store: not found")
	ErrAlreadyUsed = errors.New("store: already used")
	ErrExpired     = errors.New("store: expired")
	ErrRevoked     = errors.New("store: revoked")
	ErrTokenReuse  = errors.New("store: refresh token reuse detected")
	ErrClientMatch = errors.New("store: client_id mismatch")
)

type Client struct {
	ClientID                string
	ClientName              string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
	CreatedAt               time.Time
}

type AuthRequest struct {
	State               string
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	ClientState         string
	OIDCNonce           string
	Resource            string
	ExpiresAt           time.Time
	Consumed            bool
}

type AuthCode struct {
	CodeHash      string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Scope         string
	Subject       string
	Resource      string
	ExpiresAt     time.Time
	Used          bool
}

type TokenFamily struct {
	FamilyID  string
	ClientID  string
	Subject   string
	Scope     string
	Revoked   bool
	CreatedAt time.Time
}

type AccessToken struct {
	TokenHash string
	FamilyID  string
	ClientID  string
	Subject   string
	Scope     string
	Resource  string
	ExpiresAt time.Time
	Revoked   bool
}

type RefreshToken struct {
	TokenHash  string
	FamilyID   string
	ParentHash string
	ExpiresAt  time.Time
	Used       bool
	Revoked    bool
	CreatedAt  time.Time
}

type UILoginState struct {
	State     string
	Nonce     string
	ReturnTo  string
	ExpiresAt time.Time
	Used      bool
}

type UISession struct {
	SessionHash string
	Subject     string
	CSRFToken   string
	ExpiresAt   time.Time
	Revoked     bool
	CreatedAt   time.Time
}

const (
	maxEphemeralStates = 64
	maxDCRClients      = 32
)

type Store struct {
	db       *sql.DB
	mu       sync.Mutex
	authReqs map[string]AuthRequest
	uiStates map[string]UILoginState
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id TEXT PRIMARY KEY,
    client_name TEXT NOT NULL,
    redirect_uris_json TEXT NOT NULL,
    token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none',
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_auth_requests (
    state TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL CHECK (code_challenge_method = 'S256'),
    scope TEXT NOT NULL,
    client_state TEXT NOT NULL,
    oidc_nonce TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    consumed INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS oauth_auth_codes (
    code_hash TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    scope TEXT NOT NULL,
    subject TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS oauth_token_families (
    family_id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    subject TEXT NOT NULL,
    scope TEXT NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_access_tokens (
    token_hash TEXT PRIMARY KEY,
    family_id TEXT NOT NULL REFERENCES oauth_token_families(family_id) ON DELETE CASCADE,
    client_id TEXT NOT NULL,
    subject TEXT NOT NULL,
    scope TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS oauth_refresh_tokens (
    token_hash TEXT PRIMARY KEY,
    family_id TEXT NOT NULL REFERENCES oauth_token_families(family_id) ON DELETE CASCADE,
    parent_hash TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0,
    revoked INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS ui_login_states (
    state TEXT PRIMARY KEY,
    nonce TEXT NOT NULL,
    return_to TEXT NOT NULL DEFAULT '/ui/',
    expires_at INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ui_sessions (
    session_hash TEXT PRIMARY KEY,
    subject TEXT NOT NULL,
    csrf_token TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS shared_kv (
    namespace TEXT NOT NULL,
    key TEXT NOT NULL,
    value_json TEXT NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (namespace, key)
);
`

func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir db dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite works best with a single writer connection to avoid SQLITE_BUSY under concurrent writes.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %q: %w", p, err)
		}
	}
	if _, err := db.Exec(schemaSQL + attentionSchemaSQL + mailboxSchemaSQL + mailboxAccessSchemaSQL + mailboxPostsSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := addPostClient(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate posts: %w", err)
	}
	if dbPath != ":memory:" {
		ownerOnly(dbPath)
	}
	return &Store{
		db:       db,
		authReqs: make(map[string]AuthRequest),
		uiStates: make(map[string]UILoginState),
	}, nil
}

// ownerOnly keeps other local users out of the database, which holds secrets
// that must be sent as they are (start tokens, signing secrets).
// SQLite gives a new WAL and shm file the mode of the database file.
func ownerOnly(dbPath string) {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("database file mode not restricted", "file", filepath.Base(p), "err", err)
		}
	}
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) CreateClient(ctx context.Context, c Client) error {
	rawURIs, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	authMethod := c.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Cap total DCR rows to prevent unbounded microSD growth from CT-log scanners.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_clients`).Scan(&count); err != nil {
		return err
	}
	if count >= maxDCRClients {
		// Evict oldest unused clients (those with no active token family).
		excess := count - maxDCRClients + 1
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM oauth_clients WHERE client_id IN (
				SELECT c.client_id FROM oauth_clients c
				WHERE NOT EXISTS (
					SELECT 1 FROM oauth_token_families f
					WHERE f.client_id = c.client_id AND f.revoked = 0
				)
				AND NOT EXISTS (SELECT 1 FROM mbx_connections m WHERE m.client_id = c.client_id)
				ORDER BY c.created_at ASC
				LIMIT ?
			)
		`, excess); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_clients (client_id, client_name, redirect_uris_json, token_endpoint_auth_method, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		c.ClientID, c.ClientName, string(rawURIs), authMethod, c.CreatedAt.Unix(),
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetClient(ctx context.Context, clientID string) (Client, error) {
	var c Client
	var rawURIs string
	var createdAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT client_id, client_name, redirect_uris_json, token_endpoint_auth_method, created_at
		 FROM oauth_clients WHERE client_id = ?`,
		clientID,
	).Scan(&c.ClientID, &c.ClientName, &rawURIs, &c.TokenEndpointAuthMethod, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Client{}, ErrNotFound
	}
	if err != nil {
		return Client{}, err
	}
	if err := json.Unmarshal([]byte(rawURIs), &c.RedirectURIs); err != nil {
		return Client{}, err
	}
	c.CreatedAt = time.Unix(createdAt, 0)
	return c, nil
}

// CreateAuthRequest stores short-lived OIDC login handshakes in bounded RAM (zero microSD wear).
func (s *Store) CreateAuthRequest(_ context.Context, req AuthRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.authReqs {
		if v.Consumed || !now.Before(v.ExpiresAt) {
			delete(s.authReqs, k)
		}
	}
	if len(s.authReqs) >= maxEphemeralStates {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range s.authReqs {
			if oldestKey == "" || v.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(s.authReqs, oldestKey)
		}
	}
	req.Consumed = false
	s.authReqs[req.State] = req
	return nil
}

func (s *Store) ConsumeAuthRequest(_ context.Context, state string, now time.Time) (AuthRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.authReqs[state]
	if !ok {
		return AuthRequest{}, ErrNotFound
	}
	if req.Consumed {
		return AuthRequest{}, ErrAlreadyUsed
	}
	if !now.Before(req.ExpiresAt) {
		delete(s.authReqs, state)
		return AuthRequest{}, ErrExpired
	}
	req.Consumed = true
	s.authReqs[state] = req
	return req, nil
}

func (s *Store) CreateAuthCode(ctx context.Context, code AuthCode) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO oauth_auth_codes
		 (code_hash, client_id, redirect_uri, code_challenge, scope, subject, resource, expires_at, used)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		code.CodeHash, code.ClientID, code.RedirectURI, code.CodeChallenge,
		code.Scope, code.Subject, code.Resource, code.ExpiresAt.Unix(),
	)
	return err
}

func (s *Store) ConsumeAuthCode(ctx context.Context, codeHash string, now time.Time) (AuthCode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AuthCode{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var code AuthCode
	var expiresAt int64
	var used int
	err = tx.QueryRowContext(ctx,
		`SELECT code_hash, client_id, redirect_uri, code_challenge, scope, subject, resource, expires_at, used
		 FROM oauth_auth_codes WHERE code_hash = ?`,
		codeHash,
	).Scan(
		&code.CodeHash, &code.ClientID, &code.RedirectURI, &code.CodeChallenge,
		&code.Scope, &code.Subject, &code.Resource, &expiresAt, &used,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthCode{}, ErrNotFound
	}
	if err != nil {
		return AuthCode{}, err
	}
	code.ExpiresAt = time.Unix(expiresAt, 0)
	code.Used = used != 0
	if code.Used {
		return AuthCode{}, ErrAlreadyUsed
	}
	if !now.Before(code.ExpiresAt) {
		return AuthCode{}, ErrExpired
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_auth_codes SET used = 1 WHERE code_hash = ?`, codeHash); err != nil {
		return AuthCode{}, err
	}
	if err := tx.Commit(); err != nil {
		return AuthCode{}, err
	}
	code.Used = true
	return code, nil
}

func (s *Store) CreateTokenFamilyAndTokens(ctx context.Context, fam TokenFamily, at AccessToken, rt RefreshToken) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_token_families (family_id, client_id, subject, scope, revoked, created_at)
		 VALUES (?, ?, ?, ?, 0, ?)`,
		fam.FamilyID, fam.ClientID, fam.Subject, fam.Scope, fam.CreatedAt.Unix(),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_access_tokens (token_hash, family_id, client_id, subject, scope, resource, expires_at, revoked)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
		at.TokenHash, at.FamilyID, at.ClientID, at.Subject, at.Scope, at.Resource, at.ExpiresAt.Unix(),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_refresh_tokens (token_hash, family_id, parent_hash, expires_at, used, revoked, created_at)
		 VALUES (?, ?, ?, ?, 0, 0, ?)`,
		rt.TokenHash, rt.FamilyID, rt.ParentHash, rt.ExpiresAt.Unix(), rt.CreatedAt.Unix(),
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) LookupRefreshToken(ctx context.Context, refreshHash string) (RefreshToken, TokenFamily, error) {
	var rt RefreshToken
	var fam TokenFamily
	var rtExp, rtCreated, famCreated int64
	var rtUsed, rtRevoked, famRevoked int
	err := s.db.QueryRowContext(ctx,
		`SELECT r.token_hash, r.family_id, r.parent_hash, r.expires_at, r.used, r.revoked, r.created_at,
		        f.client_id, f.subject, f.scope, f.revoked, f.created_at
		 FROM oauth_refresh_tokens r
		 JOIN oauth_token_families f ON f.family_id = r.family_id
		 WHERE r.token_hash = ?`,
		refreshHash,
	).Scan(
		&rt.TokenHash, &rt.FamilyID, &rt.ParentHash, &rtExp, &rtUsed, &rtRevoked, &rtCreated,
		&fam.ClientID, &fam.Subject, &fam.Scope, &famRevoked, &famCreated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RefreshToken{}, TokenFamily{}, ErrNotFound
	}
	if err != nil {
		return RefreshToken{}, TokenFamily{}, err
	}
	rt.ExpiresAt = time.Unix(rtExp, 0)
	rt.Used = rtUsed != 0
	rt.Revoked = rtRevoked != 0
	rt.CreatedAt = time.Unix(rtCreated, 0)
	fam.FamilyID = rt.FamilyID
	fam.Revoked = famRevoked != 0
	fam.CreatedAt = time.Unix(famCreated, 0)
	return rt, fam, nil
}

// RotateRefreshToken performs atomic refresh token rotation with reuse detection.
// If oldRefreshHash was already used, the ENTIRE token family is immediately revoked
// and ErrTokenReuse is returned (Quint INV: reuseRevokesEntireFamily).
// If newRefresh is the old token, that one goes on, until its new end.
func (s *Store) RotateRefreshToken(ctx context.Context, oldRefreshHash, clientID string, now time.Time, newAccess AccessToken, newRefresh RefreshToken) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var familyID, famClientID string
	var rtExp int64
	var rtUsed, rtRevoked, famRevoked int
	err = tx.QueryRowContext(ctx,
		`SELECT r.family_id, r.expires_at, r.used, r.revoked, f.client_id, f.revoked
		 FROM oauth_refresh_tokens r
		 JOIN oauth_token_families f ON f.family_id = r.family_id
		 WHERE r.token_hash = ?`,
		oldRefreshHash,
	).Scan(&familyID, &rtExp, &rtUsed, &rtRevoked, &famClientID, &famRevoked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if famClientID != clientID {
		return ErrClientMatch
	}
	if rtUsed != 0 {
		// Reuse detected! Revoke the entire token family immediately and commit.
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_token_families SET revoked = 1 WHERE family_id = ?`, familyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_access_tokens SET revoked = 1 WHERE family_id = ?`, familyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked = 1 WHERE family_id = ?`, familyID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return ErrTokenReuse
	}
	if famRevoked != 0 || rtRevoked != 0 {
		return ErrRevoked
	}
	if !now.Before(time.Unix(rtExp, 0)) {
		return ErrExpired
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_access_tokens (token_hash, family_id, client_id, subject, scope, resource, expires_at, revoked)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
		newAccess.TokenHash, familyID, newAccess.ClientID, newAccess.Subject, newAccess.Scope, newAccess.Resource, newAccess.ExpiresAt.Unix(),
	); err != nil {
		return err
	}
	if newRefresh.TokenHash == oldRefreshHash {
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET expires_at = ? WHERE token_hash = ?`,
			newRefresh.ExpiresAt.Unix(), oldRefreshHash); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET used = 1 WHERE token_hash = ?`, oldRefreshHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_refresh_tokens (token_hash, family_id, parent_hash, expires_at, used, revoked, created_at)
		 VALUES (?, ?, ?, ?, 0, 0, ?)`,
		newRefresh.TokenHash, familyID, oldRefreshHash, newRefresh.ExpiresAt.Unix(), newRefresh.CreatedAt.Unix(),
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ValidateAccessToken(ctx context.Context, tokenHash string, now time.Time) (AccessToken, error) {
	var at AccessToken
	var expiresAt int64
	var atRevoked, famRevoked int
	err := s.db.QueryRowContext(ctx,
		`SELECT a.token_hash, a.family_id, a.client_id, a.subject, a.scope, a.resource, a.expires_at, a.revoked, f.revoked
		 FROM oauth_access_tokens a
		 JOIN oauth_token_families f ON f.family_id = a.family_id
		 WHERE a.token_hash = ?`,
		tokenHash,
	).Scan(&at.TokenHash, &at.FamilyID, &at.ClientID, &at.Subject, &at.Scope, &at.Resource, &expiresAt, &atRevoked, &famRevoked)
	if errors.Is(err, sql.ErrNoRows) {
		return AccessToken{}, ErrNotFound
	}
	if err != nil {
		return AccessToken{}, err
	}
	at.ExpiresAt = time.Unix(expiresAt, 0)
	at.Revoked = atRevoked != 0 || famRevoked != 0
	if at.Revoked {
		return AccessToken{}, ErrRevoked
	}
	if !now.Before(at.ExpiresAt) {
		return AccessToken{}, ErrExpired
	}
	return at, nil
}

// RevokeToken revokes either a refresh token (revoking its entire family) or an access token.
// Unknown tokens succeed silently per RFC 7009.
func (s *Store) RevokeToken(ctx context.Context, tokenHash string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var familyID string
	err = tx.QueryRowContext(ctx, `SELECT family_id FROM oauth_refresh_tokens WHERE token_hash = ?`, tokenHash).Scan(&familyID)
	if err == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_token_families SET revoked = 1 WHERE family_id = ?`, familyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_access_tokens SET revoked = 1 WHERE family_id = ?`, familyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked = 1 WHERE family_id = ?`, familyID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE oauth_access_tokens SET revoked = 1 WHERE token_hash = ?`, tokenHash); err != nil {
		return err
	}
	return tx.Commit()
}

// --- WebUI OIDC login states (in-memory, zero microSD wear) & durable sessions ---

func (s *Store) CreateUILoginState(_ context.Context, st UILoginState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.uiStates {
		if v.Used || !now.Before(v.ExpiresAt) {
			delete(s.uiStates, k)
		}
	}
	if len(s.uiStates) >= maxEphemeralStates {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range s.uiStates {
			if oldestKey == "" || v.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(s.uiStates, oldestKey)
		}
	}
	st.Used = false
	s.uiStates[st.State] = st
	return nil
}

// ConsumeUILoginState atomically marks a UI login state as used and returns it.
func (s *Store) ConsumeUILoginState(_ context.Context, state string, now time.Time) (UILoginState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.uiStates[state]
	if !ok {
		return UILoginState{}, ErrNotFound
	}
	if st.Used {
		return UILoginState{}, ErrAlreadyUsed
	}
	if !now.Before(st.ExpiresAt) {
		delete(s.uiStates, state)
		return UILoginState{}, ErrExpired
	}
	st.Used = true
	s.uiStates[state] = st
	return st, nil
}

// SweepExpired removes expired codes, tokens, and sessions only when expired rows exist
// (performs zero SQLite writes while idle to protect SBC microSD longevity).
func (s *Store) SweepExpired(ctx context.Context, now time.Time) (int64, error) {
	ts := now.Unix()
	var hasExpired int
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM oauth_auth_codes WHERE expires_at <= ? OR used = 1)
		    OR EXISTS(SELECT 1 FROM oauth_access_tokens WHERE expires_at <= ? OR revoked = 1)
		    OR EXISTS(SELECT 1 FROM oauth_refresh_tokens WHERE expires_at <= ? OR revoked = 1)
		    OR EXISTS(SELECT 1 FROM ui_sessions WHERE expires_at <= ? OR revoked = 1)
		    OR EXISTS(SELECT 1 FROM oauth_auth_requests)
		    OR EXISTS(SELECT 1 FROM ui_login_states)
	`, ts, ts, ts, ts).Scan(&hasExpired)
	if err != nil || hasExpired == 0 {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	stmts := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM oauth_auth_codes WHERE expires_at <= ? OR used = 1`, []any{ts}},
		{`DELETE FROM oauth_access_tokens WHERE expires_at <= ? OR revoked = 1`, []any{ts}},
		{`DELETE FROM oauth_refresh_tokens WHERE expires_at <= ? OR revoked = 1`, []any{ts}},
		{`DELETE FROM ui_sessions WHERE expires_at <= ? OR revoked = 1`, []any{ts}},
		{`DELETE FROM oauth_auth_requests`, nil},
		{`DELETE FROM ui_login_states`, nil},
	}
	for _, st := range stmts {
		res, err := tx.ExecContext(ctx, st.q, st.args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}

func (s *Store) CreateUISession(ctx context.Context, sess UISession) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ui_sessions (session_hash, subject, csrf_token, expires_at, revoked, created_at)
		VALUES (?, ?, ?, ?, 0, ?)
	`, sess.SessionHash, sess.Subject, sess.CSRFToken, sess.ExpiresAt.Unix(), sess.CreatedAt.Unix())
	return err
}

func (s *Store) GetUISession(ctx context.Context, sessionHash string, now time.Time) (UISession, error) {
	var sess UISession
	var expUnix, createdUnix int64
	var revoked int
	err := s.db.QueryRowContext(ctx, `
		SELECT session_hash, subject, csrf_token, expires_at, revoked, created_at
		FROM ui_sessions WHERE session_hash = ?
	`, sessionHash).Scan(&sess.SessionHash, &sess.Subject, &sess.CSRFToken, &expUnix, &revoked, &createdUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return UISession{}, ErrNotFound
	}
	if err != nil {
		return UISession{}, err
	}
	sess.ExpiresAt = time.Unix(expUnix, 0)
	sess.CreatedAt = time.Unix(createdUnix, 0)
	sess.Revoked = revoked != 0
	if sess.Revoked {
		return UISession{}, ErrRevoked
	}
	if !now.Before(sess.ExpiresAt) {
		return UISession{}, ErrExpired
	}
	return sess, nil
}

func (s *Store) RevokeUISession(ctx context.Context, sessionHash string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE ui_sessions SET revoked = 1 WHERE session_hash = ?`, sessionHash)
	return err
}
