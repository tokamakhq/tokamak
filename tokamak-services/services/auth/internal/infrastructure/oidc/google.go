package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/passwordauth"
)

const GoogleIssuer = "https://accounts.google.com"

type Google struct {
	clientID     string
	clientSecret string
	domain       string
	validator    *Validator
	client       *http.Client
}

func NewGoogle(clientID, clientSecret, domain string) (*Google, error) {
	if clientID == "" || clientSecret == "" || domain == "" {
		return nil, errors.New("direct Google sign-in requires a client ID, secret, and Workspace domain")
	}
	if email, err := passwordauth.NormalizeEmail("user@" + domain); err != nil || email != "user@"+domain {
		return nil, errors.New("invalid Google Workspace domain")
	}
	validator, err := NewValidator(Config{Issuer: GoogleIssuer, JWKSURL: "https://www.googleapis.com/oauth2/v3/certs"})
	if err != nil {
		return nil, err
	}
	// Google ID tokens can use either spelling. Store the canonical issuer.
	validator.alternateIssuer = "accounts.google.com"
	return &Google{clientID, clientSecret, domain, validator, &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (g *Google) AuthorizationURL(redirect, state, nonce, challenge string) string {
	values := url.Values{
		"client_id": {g.clientID}, "redirect_uri": {redirect}, "state": {state}, "nonce": {nonce},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"response_type": {"code"}, "scope": {"openid email profile"}, "hd": {g.domain},
		"prompt": {"select_account"},
	}
	return GoogleIssuer + "/o/oauth2/v2/auth?" + values.Encode()
}

func (g *Google) Exchange(ctx context.Context, redirect, code, verifier, nonce string) (identity.ExternalIdentity, error) {
	values := url.Values{
		"client_id": {g.clientID}, "client_secret": {g.clientSecret}, "redirect_uri": {redirect},
		"code": {code}, "code_verifier": {verifier}, "grant_type": {"authorization_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(values.Encode()))
	if err != nil {
		return identity.ExternalIdentity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client.Do(req)
	if err != nil {
		return identity.ExternalIdentity{}, err
	}
	defer resp.Body.Close()
	var result struct {
		IDToken string `json:"id_token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil {
		return identity.ExternalIdentity{}, errors.New("Google rejected the authorization code")
	}
	claims, err := g.validator.Validate(ctx, result.IDToken)
	if err != nil {
		return identity.ExternalIdentity{}, err
	}
	return g.identity(claims, nonce)
}

func (g *Google) identity(claims Claims, nonce string) (identity.ExternalIdentity, error) {
	email, err := passwordauth.NormalizeEmail(claims.Email)
	_, domain, _ := strings.Cut(email, "@")
	if err != nil || domain != g.domain || claims.HostedDomain != g.domain || !claims.EmailVerified ||
		claims.Subject == "" || len(claims.Subject) > 255 || nonce == "" || nonce != claims.Nonce ||
		len(claims.Audience) != 1 || claims.Audience[0] != g.clientID ||
		(claims.AuthorizedParty != "" && claims.AuthorizedParty != g.clientID) ||
		claims.ExpiresAt.IsZero() || claims.IssuedAt.IsZero() || claims.IssuedAt.After(time.Now().Add(time.Minute)) {
		return identity.ExternalIdentity{}, errors.New("Google identity is not eligible for this sign-in")
	}
	return identity.ExternalIdentity{
		Provider: "google", Issuer: GoogleIssuer, Subject: claims.Subject,
		Email: email, EmailVerified: true, Name: claims.Name,
	}, nil
}
