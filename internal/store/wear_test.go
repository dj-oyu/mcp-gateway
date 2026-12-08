package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestEphemeralLoginStatesNeverWriteToSQLite(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	now := time.Now()
	for i := 0; i < 80; i++ {
		_ = st.CreateAuthRequest(ctx, AuthRequest{
			State:               fmt.Sprintf("st-%d", i),
			ClientID:            "c1",
			RedirectURI:         "http://127.0.0.1/cb",
			CodeChallenge:       "ch",
			CodeChallengeMethod: "S256",
			OIDCNonce:           "n",
			ExpiresAt:           now.Add(10 * time.Minute),
		})
		_ = st.CreateUILoginState(ctx, UILoginState{
			State:     fmt.Sprintf("ui.%d", i),
			Nonce:     "n",
			ReturnTo:  "/ui/",
			ExpiresAt: now.Add(10 * time.Minute),
		})
	}

	var authRows, uiRows int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM oauth_auth_requests`).Scan(&authRows)
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM ui_login_states`).Scan(&uiRows)
	if authRows != 0 || uiRows != 0 {
		t.Fatalf("expected 0 sqlite rows for ephemeral states, got auth=%d ui=%d", authRows, uiRows)
	}
	if len(st.authReqs) > maxEphemeralStates || len(st.uiStates) > maxEphemeralStates {
		t.Fatalf("in-memory maps exceeded cap: auth=%d ui=%d", len(st.authReqs), len(st.uiStates))
	}
}

func TestDCRClientCapEvictsOldestUnusedAndSweepExpired(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	for i := 0; i < maxDCRClients+10; i++ {
		if err := st.CreateClient(ctx, Client{
			ClientID:     fmt.Sprintf("cid-%02d", i),
			ClientName:   "scanner",
			RedirectURIs: []string{"http://127.0.0.1/cb"},
			CreatedAt:    base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("create client %d: %v", i, err)
		}
	}

	var count int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM oauth_clients`).Scan(&count)
	if count > maxDCRClients {
		t.Fatalf("expected <= %d clients, got %d", maxDCRClients, count)
	}

	// Expired session swept cleanly; second sweep is a 0-row no-op
	if err := st.CreateUISession(ctx, UISession{
		SessionHash: "expired-hash",
		Subject:     "owner",
		CSRFToken:   "csrf",
		ExpiresAt:   base,
		CreatedAt:   base,
	}); err != nil {
		t.Fatalf("create ui session: %v", err)
	}
	n1, err := st.SweepExpired(ctx, time.Now())
	if err != nil || n1 != 1 {
		t.Fatalf("expected 1 swept row, got %d err=%v", n1, err)
	}
	n2, err := st.SweepExpired(ctx, time.Now())
	if err != nil || n2 != 0 {
		t.Fatalf("expected 0 swept rows on clean db, got %d err=%v", n2, err)
	}
}
