package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStore_ClientCRUD(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	c := store.Client{
		ClientID:                "client-123",
		ClientName:              "Gemini CLI",
		RedirectURIs:            []string{"http://127.0.0.1:4321/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               time.Unix(1000, 0),
	}
	if err := st.CreateClient(ctx, c); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}

	got, err := st.GetClient(ctx, "client-123")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	if got.ClientName != c.ClientName || len(got.RedirectURIs) != 1 || got.RedirectURIs[0] != c.RedirectURIs[0] {
		t.Fatalf("unexpected client: %+v", got)
	}

	_, err = st.GetClient(ctx, "missing")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestStore_AuthRequestSingleConsumeAndExpiry(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	now := time.Unix(2000, 0)
	if err := st.CreateClient(ctx, store.Client{
		ClientID:                "c1",
		ClientName:              "cli",
		RedirectURIs:            []string{"http://127.0.0.1:8000/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
	}); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}

	req := store.AuthRequest{
		State:               "state-1",
		ClientID:            "c1",
		RedirectURI:         "http://127.0.0.1:8000/cb",
		CodeChallenge:       "challenge-abc",
		CodeChallengeMethod: "S256",
		Scope:               "mcp",
		ClientState:         "c-state",
		OIDCNonce:           "nonce-xyz",
		Resource:            "https://sbc.ts.net/mcp",
		ExpiresAt:           now.Add(10 * time.Minute),
	}
	if err := st.CreateAuthRequest(ctx, req); err != nil {
		t.Fatalf("CreateAuthRequest: %v", err)
	}

	// First consume succeeds
	got, err := st.ConsumeAuthRequest(ctx, "state-1", now.Add(1*time.Minute))
	if err != nil {
		t.Fatalf("ConsumeAuthRequest #1: %v", err)
	}
	if got.OIDCNonce != "nonce-xyz" || got.ClientState != "c-state" {
		t.Fatalf("unexpected auth request: %+v", got)
	}

	// Second consume fails (single-use)
	if _, err := st.ConsumeAuthRequest(ctx, "state-1", now.Add(2*time.Minute)); !errors.Is(err, store.ErrAlreadyUsed) {
		t.Fatalf("expected ErrAlreadyUsed on second consume, got %v", err)
	}

	// Expired request fails
	req2 := req
	req2.State = "state-expired"
	req2.ExpiresAt = now.Add(1 * time.Second)
	if err := st.CreateAuthRequest(ctx, req2); err != nil {
		t.Fatalf("CreateAuthRequest #2: %v", err)
	}
	if _, err := st.ConsumeAuthRequest(ctx, "state-expired", now.Add(2*time.Second)); !errors.Is(err, store.ErrExpired) {
		t.Fatalf("expected ErrExpired, got %v", err)
	}
}

func TestStore_AuthCodeSingleUseAndTokenRotationWithReuseDetection(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	now := time.Unix(3000, 0)
	if err := st.CreateClient(ctx, store.Client{
		ClientID:                "c1",
		ClientName:              "cli",
		RedirectURIs:            []string{"http://127.0.0.1:8000/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
	}); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}

	code := store.AuthCode{
		CodeHash:      "code-hash-1",
		ClientID:      "c1",
		RedirectURI:   "http://127.0.0.1:8000/cb",
		CodeChallenge: "chal-1",
		Scope:         "mcp",
		Subject:       "google-sub-owner",
		Resource:      "https://sbc.ts.net/mcp",
		ExpiresAt:     now.Add(5 * time.Minute),
	}
	if err := st.CreateAuthCode(ctx, code); err != nil {
		t.Fatalf("CreateAuthCode: %v", err)
	}

	// Consume auth code once
	gotCode, err := st.ConsumeAuthCode(ctx, "code-hash-1", now.Add(1*time.Minute))
	if err != nil {
		t.Fatalf("ConsumeAuthCode #1: %v", err)
	}
	if gotCode.Subject != "google-sub-owner" {
		t.Fatalf("unexpected subject: %s", gotCode.Subject)
	}
	// Second consume fails (INV: codeSingleUse)
	if _, err := st.ConsumeAuthCode(ctx, "code-hash-1", now.Add(1*time.Minute)); !errors.Is(err, store.ErrAlreadyUsed) {
		t.Fatalf("expected ErrAlreadyUsed, got %v", err)
	}

	// Issue initial token family + access + refresh
	err = st.CreateTokenFamilyAndTokens(ctx,
		store.TokenFamily{FamilyID: "fam-1", ClientID: "c1", Subject: "google-sub-owner", Scope: "mcp", CreatedAt: now},
		store.AccessToken{TokenHash: "at-1", FamilyID: "fam-1", ClientID: "c1", Subject: "google-sub-owner", Scope: "mcp", ExpiresAt: now.Add(time.Hour)},
		store.RefreshToken{TokenHash: "rt-1", FamilyID: "fam-1", ExpiresAt: now.Add(24 * time.Hour), CreatedAt: now},
	)
	if err != nil {
		t.Fatalf("CreateTokenFamilyAndTokens: %v", err)
	}

	// Access token at-1 is active
	at, err := st.ValidateAccessToken(ctx, "at-1", now.Add(10*time.Minute))
	if err != nil || at.Subject != "google-sub-owner" {
		t.Fatalf("ValidateAccessToken(at-1) failed: %v, %+v", err, at)
	}

	// Rotate rt-1 -> at-2 + rt-2
	err = st.RotateRefreshToken(ctx, "rt-1", "c1", now.Add(15*time.Minute),
		store.AccessToken{TokenHash: "at-2", FamilyID: "fam-1", ClientID: "c1", Subject: "google-sub-owner", Scope: "mcp", ExpiresAt: now.Add(2 * time.Hour)},
		store.RefreshToken{TokenHash: "rt-2", FamilyID: "fam-1", ParentHash: "rt-1", ExpiresAt: now.Add(48 * time.Hour), CreatedAt: now.Add(15 * time.Minute)},
	)
	if err != nil {
		t.Fatalf("RotateRefreshToken(rt-1): %v", err)
	}

	// Both at-1 and at-2 active before reuse
	if _, err := st.ValidateAccessToken(ctx, "at-2", now.Add(20*time.Minute)); err != nil {
		t.Fatalf("ValidateAccessToken(at-2) should be valid: %v", err)
	}

	// REUSE DETECTION: replaying rt-1 must return ErrTokenReuse and revoke the ENTIRE family!
	err = st.RotateRefreshToken(ctx, "rt-1", "c1", now.Add(25*time.Minute),
		store.AccessToken{TokenHash: "at-3", FamilyID: "fam-1", ClientID: "c1", Subject: "google-sub-owner", Scope: "mcp", ExpiresAt: now.Add(3 * time.Hour)},
		store.RefreshToken{TokenHash: "rt-3", FamilyID: "fam-1", ParentHash: "rt-1", ExpiresAt: now.Add(72 * time.Hour), CreatedAt: now.Add(25 * time.Minute)},
	)
	if !errors.Is(err, store.ErrTokenReuse) {
		t.Fatalf("expected ErrTokenReuse on replayed rt-1, got %v", err)
	}

	// INV: revokedFamilyHasNoActiveTokens -> at-1, at-2, and rt-2 must all be rejected now!
	if _, err := st.ValidateAccessToken(ctx, "at-1", now.Add(26*time.Minute)); !errors.Is(err, store.ErrRevoked) {
		t.Fatalf("expected ErrRevoked for at-1 after reuse, got %v", err)
	}
	if _, err := st.ValidateAccessToken(ctx, "at-2", now.Add(26*time.Minute)); !errors.Is(err, store.ErrRevoked) {
		t.Fatalf("expected ErrRevoked for at-2 after reuse, got %v", err)
	}
	err = st.RotateRefreshToken(ctx, "rt-2", "c1", now.Add(26*time.Minute),
		store.AccessToken{TokenHash: "at-4", FamilyID: "fam-1", ClientID: "c1", Subject: "google-sub-owner", Scope: "mcp", ExpiresAt: now.Add(3 * time.Hour)},
		store.RefreshToken{TokenHash: "rt-4", FamilyID: "fam-1", ParentHash: "rt-2", ExpiresAt: now.Add(72 * time.Hour), CreatedAt: now.Add(26 * time.Minute)},
	)
	if !errors.Is(err, store.ErrRevoked) {
		t.Fatalf("expected ErrRevoked for rt-2 after family revocation, got %v", err)
	}
}

func TestStore_RevokeToken(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	now := time.Unix(4000, 0)
	_ = st.CreateClient(ctx, store.Client{
		ClientID:                "c1",
		ClientName:              "cli",
		RedirectURIs:            []string{"http://127.0.0.1:8000/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
	})
	_ = st.CreateTokenFamilyAndTokens(ctx,
		store.TokenFamily{FamilyID: "fam-a", ClientID: "c1", Subject: "owner", Scope: "mcp", CreatedAt: now},
		store.AccessToken{TokenHash: "at-a", FamilyID: "fam-a", ClientID: "c1", Subject: "owner", Scope: "mcp", ExpiresAt: now.Add(time.Hour)},
		store.RefreshToken{TokenHash: "rt-a", FamilyID: "fam-a", ExpiresAt: now.Add(24 * time.Hour), CreatedAt: now},
	)

	// Revoking refresh token revokes the entire family (including access token)
	if err := st.RevokeToken(ctx, "rt-a"); err != nil {
		t.Fatalf("RevokeToken(rt-a): %v", err)
	}
	if _, err := st.ValidateAccessToken(ctx, "at-a", now.Add(time.Minute)); !errors.Is(err, store.ErrRevoked) {
		t.Fatalf("expected ErrRevoked for at-a after revoking rt-a, got %v", err)
	}

	// Revoking unknown token succeeds (RFC 7009 idempotent 200 OK)
	if err := st.RevokeToken(ctx, "non-existent"); err != nil {
		t.Fatalf("RevokeToken(non-existent) should not error, got %v", err)
	}
}
