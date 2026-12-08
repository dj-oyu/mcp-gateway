package oauth

import (
	"context"
	"fmt"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const googleIssuerURL = "https://accounts.google.com"

type GoogleOIDC struct {
	oauth2Cfg *oauth2.Config
	verifier  *oidc.IDTokenVerifier
}

func NewGoogleOIDC(ctx context.Context, clientID, clientSecret, issuerURL string) (*GoogleOIDC, error) {
	provider, err := oidc.NewProvider(ctx, googleIssuerURL)
	if err != nil {
		return nil, fmt.Errorf("init google oidc provider: %w", err)
	}
	cfg := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  strings.TrimRight(issuerURL, "/") + "/oauth/google/callback",
		Endpoint:     provider.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID},
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: clientID})
	return &GoogleOIDC{
		oauth2Cfg: cfg,
		verifier:  verifier,
	}, nil
}

func (g *GoogleOIDC) AuthCodeURL(state, nonce string) string {
	return g.oauth2Cfg.AuthCodeURL(
		state,
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("prompt", "select_account"),
	)
}

func (g *GoogleOIDC) ExchangeAndVerify(ctx context.Context, code, expectedNonce string) (OIDCIdentity, error) {
	tok, err := g.oauth2Cfg.Exchange(ctx, code)
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("google token exchange: %w", err)
	}
	rawIDToken, ok := tok.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return OIDCIdentity{}, fmt.Errorf("missing id_token in google response")
	}
	idToken, err := g.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("verify id_token: %w", err)
	}
	if idToken.Nonce != expectedNonce {
		return OIDCIdentity{}, fmt.Errorf("oidc nonce mismatch")
	}
	return OIDCIdentity{
		Subject: idToken.Subject,
		Nonce:   idToken.Nonce,
	}, nil
}
