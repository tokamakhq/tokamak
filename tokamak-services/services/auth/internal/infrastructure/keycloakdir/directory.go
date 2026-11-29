// Package keycloakdir implements application.CredentialDirectory against a
// Keycloak realm.
//
// Two clients are involved and they must not be confused:
//
//   - The LOGIN client is the realm's public browser client (the one the
//     SPAs use for the redirect flow). The password grant is made with it so
//     the resulting refresh token is redeemable through core's existing
//     /v1/auth/oidc/token proxy, which only ever sends that client's id. The
//     client needs "Direct access grants" enabled.
//   - The SERVICE client is a confidential client with a service account
//     holding realm-management's manage-users and view-users roles. It is
//     used only for account administration (create, verify, reset) and its
//     secret never leaves this service.
package keycloakdir

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/idpsync"
	"tokamak/auth/internal/domain/passwordauth"
)

const (
	maxResponseBytes = 256 << 10
	requestTimeout   = 10 * time.Second
	// tokenRefreshMargin renews the service token before it expires so an
	// in-flight admin call never carries a just-expired bearer.
	tokenRefreshMargin = 30 * time.Second
)

// Config names the realm and the two clients.
type Config struct {
	// BaseURL is Keycloak's address as THIS service reaches it (often an
	// in-cluster name), not the public hostname browsers use.
	BaseURL             string
	Realm               string
	LoginClientID       string
	ServiceClientID     string
	ServiceClientSecret string
}

// Directory talks to one Keycloak realm.
type Directory struct {
	cfg  Config
	http *http.Client

	mu           sync.Mutex
	serviceToken string
	serviceExp   time.Time
}

// New validates cfg. It returns nil, nil when password sign-in is not
// configured at all, so callers can wire it unconditionally.
func New(cfg Config) (*Directory, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.Realm = strings.TrimSpace(cfg.Realm)
	cfg.LoginClientID = strings.TrimSpace(cfg.LoginClientID)
	cfg.ServiceClientID = strings.TrimSpace(cfg.ServiceClientID)
	if cfg.BaseURL == "" && cfg.Realm == "" {
		return nil, nil
	}
	if cfg.BaseURL == "" || cfg.Realm == "" || cfg.LoginClientID == "" {
		return nil, errors.New("keycloak directory: base URL, realm and login client id are required")
	}
	if cfg.ServiceClientID == "" || strings.TrimSpace(cfg.ServiceClientSecret) == "" {
		return nil, errors.New("keycloak directory: service client id and secret are required")
	}
	parsed, err := url.Parse(cfg.BaseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("keycloak directory: base URL must be an absolute http(s) URL")
	}
	return &Directory{cfg: cfg, http: &http.Client{Timeout: requestTimeout}}, nil
}

func (d *Directory) realmURL(path string) string {
	return d.cfg.BaseURL + "/realms/" + url.PathEscape(d.cfg.Realm) + path
}

func (d *Directory) adminURL(path string) string {
	return d.cfg.BaseURL + "/admin/realms/" + url.PathEscape(d.cfg.Realm) + path
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshExpiresIn int    `json:"refresh_expires_in"`
	Scope            string `json:"scope"`
}

type oauthError struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	ErrorMessage     string `json:"errorMessage"`
}

// PasswordGrant implements application.CredentialDirectory.
func (d *Directory) PasswordGrant(ctx context.Context, email, password, clientIP string) (passwordauth.TokenSet, error) {
	form := url.Values{}
	form.Set("grant_type", "password")
	form.Set("client_id", d.cfg.LoginClientID)
	form.Set("username", email)
	form.Set("password", password)
	form.Set("scope", "openid profile email")
	status, body, err := d.postForm(ctx, d.realmURL("/protocol/openid-connect/token"), form, clientIP)
	if err != nil {
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	if status != http.StatusOK {
		return passwordauth.TokenSet{}, classifyGrantError(status, body)
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	return passwordauth.TokenSet{
		AccessToken:      tok.AccessToken,
		RefreshToken:     tok.RefreshToken,
		TokenType:        defaultTokenType(tok.TokenType),
		ExpiresIn:        tok.ExpiresIn,
		RefreshExpiresIn: tok.RefreshExpiresIn,
		Scope:            tok.Scope,
		EmailVerified:    emailVerifiedClaim(tok.AccessToken),
	}, nil
}

// classifyGrantError maps Keycloak's token-endpoint refusals. Disabled and
// temporarily locked accounts deliberately read as invalid credentials, so
// the response does not reveal an account's state to a guesser.
func classifyGrantError(status int, body []byte) error {
	var oe oauthError
	_ = json.Unmarshal(body, &oe)
	desc := strings.ToLower(oe.ErrorDescription)
	switch {
	case status >= 500:
		return passwordauth.ErrProviderUnavailable
	case oe.Error == "invalid_grant" && strings.Contains(desc, "not fully set up"):
		return passwordauth.ErrAccountSetupRequired
	case oe.Error == "invalid_grant":
		return passwordauth.ErrInvalidCredentials
	case oe.Error == "unauthorized_client" || oe.Error == "invalid_client":
		// Configuration, not the caller: the login client is missing or has
		// direct access grants turned off.
		log.Error().Str("error", oe.Error).Str("description", oe.ErrorDescription).
			Msg("keycloak refused the password grant client; enable Direct access grants on the login client")
		return passwordauth.ErrProviderUnavailable
	case status == http.StatusUnauthorized || status == http.StatusBadRequest:
		return passwordauth.ErrInvalidCredentials
	default:
		return passwordauth.ErrProviderUnavailable
	}
}

// EndSession implements application.CredentialDirectory.
func (d *Directory) EndSession(ctx context.Context, refreshToken string) error {
	form := url.Values{}
	form.Set("client_id", d.cfg.LoginClientID)
	form.Set("refresh_token", refreshToken)
	status, _, err := d.postForm(ctx, d.realmURL("/protocol/openid-connect/logout"), form, "")
	if err != nil {
		return err
	}
	if status >= 300 {
		return fmt.Errorf("keycloak logout: status %d", status)
	}
	return nil
}

type userRepresentation struct {
	ID              string   `json:"id,omitempty"`
	Username        string   `json:"username,omitempty"`
	Email           string   `json:"email,omitempty"`
	EmailVerified   bool     `json:"emailVerified"`
	Enabled         bool     `json:"enabled"`
	FirstName       string   `json:"firstName,omitempty"`
	LastName        string   `json:"lastName,omitempty"`
	RequiredActions []string `json:"requiredActions,omitempty"`
}

func (u userRepresentation) toDomain() passwordauth.DirectoryUser {
	return passwordauth.DirectoryUser{
		ID:              u.ID,
		Email:           u.Email,
		EmailVerified:   u.EmailVerified,
		Enabled:         u.Enabled,
		FirstName:       u.FirstName,
		LastName:        u.LastName,
		RequiredActions: u.RequiredActions,
	}
}

// FindUserByEmail implements application.CredentialDirectory.
func (d *Directory) FindUserByEmail(ctx context.Context, email string) (passwordauth.DirectoryUser, bool, error) {
	q := url.Values{}
	q.Set("email", email)
	q.Set("exact", "true")
	q.Set("briefRepresentation", "false")
	status, body, err := d.admin(ctx, http.MethodGet, "/users?"+q.Encode(), nil)
	if err != nil {
		return passwordauth.DirectoryUser{}, false, err
	}
	if status != http.StatusOK {
		return passwordauth.DirectoryUser{}, false, fmt.Errorf("keycloak find user: status %d", status)
	}
	var users []userRepresentation
	if err := json.Unmarshal(body, &users); err != nil {
		return passwordauth.DirectoryUser{}, false, fmt.Errorf("keycloak find user: %w", err)
	}
	for _, u := range users {
		if strings.EqualFold(strings.TrimSpace(u.Email), email) {
			return u.toDomain(), true, nil
		}
	}
	return passwordauth.DirectoryUser{}, false, nil
}

func (d *Directory) getUserRepresentation(ctx context.Context, id string) (userRepresentation, bool, error) {
	status, body, err := d.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(id), nil)
	if err != nil {
		return userRepresentation{}, false, err
	}
	if status == http.StatusNotFound {
		return userRepresentation{}, false, nil
	}
	if status != http.StatusOK {
		return userRepresentation{}, false, fmt.Errorf("keycloak get user: status %d", status)
	}
	var u userRepresentation
	if err := json.Unmarshal(body, &u); err != nil {
		return userRepresentation{}, false, fmt.Errorf("keycloak get user: %w", err)
	}
	return u, true, nil
}

// GetUser implements application.CredentialDirectory.
func (d *Directory) GetUser(ctx context.Context, id string) (passwordauth.DirectoryUser, bool, error) {
	u, ok, err := d.getUserRepresentation(ctx, id)
	if err != nil || !ok {
		return passwordauth.DirectoryUser{}, ok, err
	}
	return u.toDomain(), true, nil
}

// AccountState implements application.IdPDirectory for the lifecycle sync.
// It is deliberately stricter than GetUser about what counts as an answer:
//
//   - 200 with a parsable body: enabled or disabled, as the account says.
//   - 404 whose body is Keycloak's own "User not found": the account is gone.
//     A 404 with any other body (a proxy, a renamed realm path) proves
//     nothing about the account and reads as an outage.
//   - transport errors, 5xx, 429, and 401/403 (the service client lost its
//     credential or its view-users role) are directory-wide failures, so the
//     run stops instead of treating every account as missing.
//   - anything else is an unexpected answer about this one account.
func (d *Directory) AccountState(ctx context.Context, id string) (idpsync.AccountState, error) {
	if strings.TrimSpace(id) == "" {
		return idpsync.AccountUnknown, errors.New("keycloak account state: empty subject")
	}
	status, body, err := d.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(id), nil)
	if err != nil {
		return idpsync.AccountUnknown, fmt.Errorf("%w: %w", idpsync.ErrDirectoryUnavailable, err)
	}
	switch {
	case status == http.StatusOK:
		var u userRepresentation
		if err := json.Unmarshal(body, &u); err != nil || u.ID == "" {
			return idpsync.AccountUnknown, fmt.Errorf("keycloak account state: unreadable user body")
		}
		if u.Enabled {
			return idpsync.AccountEnabled, nil
		}
		return idpsync.AccountDisabled, nil
	case status == http.StatusNotFound:
		var oe oauthError
		_ = json.Unmarshal(body, &oe)
		if strings.Contains(strings.ToLower(oe.Error+" "+oe.ErrorMessage), "user not found") {
			return idpsync.AccountMissing, nil
		}
		return idpsync.AccountUnknown, fmt.Errorf("%w: keycloak answered 404 without a user-not-found body", idpsync.ErrDirectoryUnavailable)
	case status >= 500, status == http.StatusTooManyRequests, status == http.StatusUnauthorized, status == http.StatusForbidden:
		return idpsync.AccountUnknown, fmt.Errorf("%w: keycloak admin status %d", idpsync.ErrDirectoryUnavailable, status)
	default:
		return idpsync.AccountUnknown, fmt.Errorf("keycloak account state: status %d", status)
	}
}

type credentialRepresentation struct {
	ID          string `json:"id,omitempty"`
	Type        string `json:"type"`
	Value       string `json:"value,omitempty"`
	Temporary   bool   `json:"temporary"`
	CreatedDate int64  `json:"createdDate,omitempty"`
}

// CreateUser implements application.CredentialDirectory.
func (d *Directory) CreateUser(ctx context.Context, in passwordauth.NewUser) (string, error) {
	payload := struct {
		userRepresentation
		Credentials []credentialRepresentation `json:"credentials"`
	}{
		userRepresentation: userRepresentation{
			Username:      in.Email,
			Email:         in.Email,
			EmailVerified: in.EmailVerified,
			Enabled:       true,
			FirstName:     in.FirstName,
			LastName:      in.LastName,
		},
		Credentials: []credentialRepresentation{},
	}
	if in.Password != "" {
		payload.Credentials = []credentialRepresentation{{Type: "password", Value: in.Password, Temporary: false}}
	}
	status, body, location, err := d.adminWithLocation(ctx, http.MethodPost, "/users", payload)
	if err != nil {
		return "", passwordauth.ErrProviderUnavailable
	}
	switch {
	case status == http.StatusConflict:
		return "", passwordauth.ErrUserExists
	case status == http.StatusBadRequest:
		return "", policyError(body)
	case status != http.StatusCreated:
		return "", passwordauth.ErrProviderUnavailable
	}
	id := location[strings.LastIndex(location, "/")+1:]
	if id == "" {
		// Older servers omit Location; look the new account up instead.
		user, ok, err := d.FindUserByEmail(ctx, in.Email)
		if err != nil || !ok {
			return "", passwordauth.ErrProviderUnavailable
		}
		id = user.ID
	}
	return id, nil
}

// policyError turns a 400 from user creation or password reset into a
// user-facing refusal. Keycloak reports password-policy failures there.
func policyError(body []byte) error {
	var oe oauthError
	_ = json.Unmarshal(body, &oe)
	msg := strings.TrimSpace(oe.ErrorDescription)
	if msg == "" {
		msg = strings.TrimSpace(oe.ErrorMessage)
	}
	lower := strings.ToLower(msg + " " + oe.Error)
	if strings.Contains(lower, "password") {
		if msg == "" || strings.HasPrefix(msg, "invalidPassword") {
			msg = "The password does not meet this workspace's password policy."
		}
		return &passwordauth.WeakPasswordError{Message: msg}
	}
	if strings.Contains(lower, "email") {
		return passwordauth.ErrInvalidEmail
	}
	return passwordauth.ErrProviderUnavailable
}

// MarkEmailVerified implements application.CredentialDirectory. A stored
// VERIFY_EMAIL required action is removed with it; other required actions
// (for example an administrator-requested TOTP setup) are kept.
func (d *Directory) MarkEmailVerified(ctx context.Context, id string) error {
	u, ok, err := d.getUserRepresentation(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return passwordauth.ErrDirectoryUserNotFound
	}
	actions := make([]string, 0, len(u.RequiredActions))
	for _, a := range u.RequiredActions {
		if a != "VERIFY_EMAIL" {
			actions = append(actions, a)
		}
	}
	update := map[string]any{"emailVerified": true, "requiredActions": actions}
	status, _, err := d.admin(ctx, http.MethodPut, "/users/"+url.PathEscape(id), update)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusOK {
		return fmt.Errorf("keycloak verify email: status %d", status)
	}
	return nil
}

// SetPassword implements application.CredentialDirectory.
func (d *Directory) SetPassword(ctx context.Context, id, password string) error {
	cred := credentialRepresentation{Type: "password", Value: password, Temporary: false}
	status, body, err := d.admin(ctx, http.MethodPut, "/users/"+url.PathEscape(id)+"/reset-password", cred)
	if err != nil {
		return passwordauth.ErrProviderUnavailable
	}
	switch status {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusBadRequest:
		return policyError(body)
	case http.StatusNotFound:
		return passwordauth.ErrInvalidLink
	default:
		return passwordauth.ErrProviderUnavailable
	}
}

func (d *Directory) credentials(ctx context.Context, id string) ([]credentialRepresentation, error) {
	status, body, err := d.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(id)+"/credentials", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("keycloak credentials: status %d", status)
	}
	var creds []credentialRepresentation
	if err := json.Unmarshal(body, &creds); err != nil {
		return nil, fmt.Errorf("keycloak credentials: %w", err)
	}
	return creds, nil
}

// ClearPassword implements application.CredentialDirectory: it deletes every
// password credential the account holds and leaves its other credentials
// alone.
func (d *Directory) ClearPassword(ctx context.Context, id string) error {
	creds, err := d.credentials(ctx, id)
	if err != nil {
		return err
	}
	for _, c := range creds {
		if c.Type != "password" || c.ID == "" {
			continue
		}
		status, _, err := d.admin(ctx, http.MethodDelete, "/users/"+url.PathEscape(id)+"/credentials/"+url.PathEscape(c.ID), nil)
		if err != nil {
			return err
		}
		if status != http.StatusNoContent && status != http.StatusOK && status != http.StatusNotFound {
			return fmt.Errorf("keycloak delete credential: status %d", status)
		}
	}
	return nil
}

// HasSecondFactor implements application.CredentialDirectory: whether the
// account has an authenticator-app, security-key or passkey credential.
func (d *Directory) HasSecondFactor(ctx context.Context, id string) (bool, error) {
	creds, err := d.credentials(ctx, id)
	if err != nil {
		return false, err
	}
	for _, c := range creds {
		switch c.Type {
		case "otp", "webauthn", "webauthn-passwordless":
			return true, nil
		}
	}
	return false, nil
}

// PasswordFingerprint implements application.CredentialDirectory.
func (d *Directory) PasswordFingerprint(ctx context.Context, id string) (string, error) {
	creds, err := d.credentials(ctx, id)
	if err != nil {
		return "", err
	}
	for _, c := range creds {
		if c.Type == "password" {
			return passwordauth.CredentialFingerprint(c.ID, c.CreatedDate), nil
		}
	}
	return passwordauth.CredentialFingerprint("", 0), nil
}

// LogoutAllSessions implements application.CredentialDirectory.
func (d *Directory) LogoutAllSessions(ctx context.Context, id string) error {
	status, _, err := d.admin(ctx, http.MethodPost, "/users/"+url.PathEscape(id)+"/logout", nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusOK {
		return fmt.Errorf("keycloak logout user: status %d", status)
	}
	return nil
}

// ── transport ───────────────────────────────────────────────────────────

func (d *Directory) postForm(ctx context.Context, endpoint string, form url.Values, clientIP string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// Best-effort attribution in Keycloak's event log, as core's token proxy
	// does. Not a security control: the value derives from caller headers.
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	return d.do(req)
}

func (d *Directory) do(req *http.Request) (int, []byte, error) {
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > maxResponseBytes {
		return 0, nil, errors.New("keycloak response too large")
	}
	return resp.StatusCode, body, nil
}

func (d *Directory) admin(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	status, body, _, err := d.adminWithLocation(ctx, method, path, payload)
	return status, body, err
}

func (d *Directory) adminWithLocation(ctx context.Context, method, path string, payload any) (int, []byte, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := d.accessToken(ctx, attempt > 0)
		if err != nil {
			return 0, nil, "", err
		}
		var reader io.Reader
		if payload != nil {
			raw, err := json.Marshal(payload)
			if err != nil {
				return 0, nil, "", err
			}
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, d.adminURL(path), reader)
		if err != nil {
			return 0, nil, "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := d.http.Do(req)
		if err != nil {
			return 0, nil, "", err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return 0, nil, "", readErr
		}
		// A 401 means the cached service token was revoked or rotated early;
		// fetch a fresh one once.
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if resp.StatusCode == http.StatusForbidden {
			log.Error().Str("path", path).Msg("keycloak service client lacks realm-management roles (manage-users, view-users)")
		}
		return resp.StatusCode, body, resp.Header.Get("Location"), nil
	}
	return 0, nil, "", errors.New("keycloak admin: unauthorized")
}

// accessToken returns a cached client-credentials token for the service
// client, fetching a new one when it is close to expiry or force is set.
func (d *Directory) accessToken(ctx context.Context, force bool) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !force && d.serviceToken != "" && time.Now().Add(tokenRefreshMargin).Before(d.serviceExp) {
		return d.serviceToken, nil
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", d.cfg.ServiceClientID)
	form.Set("client_secret", d.cfg.ServiceClientSecret)
	status, body, err := d.postForm(ctx, d.realmURL("/protocol/openid-connect/token"), form, "")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("keycloak service token: status %d", status)
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", errors.New("keycloak service token: malformed response")
	}
	d.serviceToken = tok.AccessToken
	d.serviceExp = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return d.serviceToken, nil
}

// emailVerifiedClaim reads email_verified from a token this service just
// received from Keycloak over its own back channel. The token is not trusted
// for anything else here; every later request validates it in full.
func emailVerifiedClaim(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		EmailVerified bool `json:"email_verified"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return false
	}
	return claims.EmailVerified
}

func defaultTokenType(t string) string {
	if strings.TrimSpace(t) == "" {
		return "Bearer"
	}
	return t
}
