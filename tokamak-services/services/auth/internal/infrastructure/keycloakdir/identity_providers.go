package keycloakdir

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
)

// IdentityProvider is the slice of Keycloak's IdentityProviderRepresentation
// an organization connection writes.
type IdentityProvider struct {
	Alias                     string            `json:"alias"`
	DisplayName               string            `json:"displayName,omitempty"`
	ProviderID                string            `json:"providerId"`
	Enabled                   bool              `json:"enabled"`
	TrustEmail                bool              `json:"trustEmail"`
	StoreToken                bool              `json:"storeToken"`
	HideOnLogin               bool              `json:"hideOnLogin"`
	FirstBrokerLoginFlowAlias string            `json:"firstBrokerLoginFlowAlias,omitempty"`
	Config                    map[string]string `json:"config"`
}

// IdentityProviderMapper is an IdentityProviderMapperRepresentation.
type IdentityProviderMapper struct {
	ID                     string            `json:"id,omitempty"`
	Name                   string            `json:"name"`
	IdentityProviderAlias  string            `json:"identityProviderAlias"`
	IdentityProviderMapper string            `json:"identityProviderMapper"`
	Config                 map[string]string `json:"config"`
}

func keycloakError(op string, status int, body []byte) error {
	var parsed struct {
		Error        string `json:"error"`
		ErrorMessage string `json:"errorMessage"`
	}
	_ = json.Unmarshal(body, &parsed)
	msg := parsed.ErrorMessage
	if msg == "" {
		msg = parsed.Error
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Errorf("keycloak %s: %d %s", op, status, msg)
}

// ImportProviderDocument has Keycloak parse an OIDC discovery document or SAML
// metadata that the caller already fetched, and returns the provider config
// it derives. The document is uploaded, so Keycloak itself fetches nothing.
func (d *Directory) ImportProviderDocument(ctx context.Context, providerID string, document []byte) (map[string]string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("providerId", providerID); err != nil {
		return nil, err
	}
	part, err := form.CreateFormFile("file", "metadata")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(document); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		token, err := d.accessToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.adminURL("/identity-provider/import-config"), bytes.NewReader(body.Bytes()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", form.FormDataContentType())
		status, raw, err := d.do(req)
		if err != nil {
			return nil, err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if status != http.StatusOK {
			return nil, keycloakError("import provider metadata", status, raw)
		}
		var config map[string]string
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, fmt.Errorf("keycloak import provider metadata: %w", err)
		}
		return config, nil
	}
	return nil, fmt.Errorf("keycloak import provider metadata: unauthorized")
}

// GetIdentityProvider returns the provider with alias, or (nil, nil).
func (d *Directory) GetIdentityProvider(ctx context.Context, alias string) (*IdentityProvider, error) {
	status, body, err := d.admin(ctx, http.MethodGet, "/identity-provider/instances/"+url.PathEscape(alias), nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, keycloakError("read identity provider", status, body)
	}
	var idp IdentityProvider
	if err := json.Unmarshal(body, &idp); err != nil {
		return nil, err
	}
	return &idp, nil
}

// SaveIdentityProvider creates the provider, or replaces it when it exists.
func (d *Directory) SaveIdentityProvider(ctx context.Context, idp IdentityProvider) error {
	existing, err := d.GetIdentityProvider(ctx, idp.Alias)
	if err != nil {
		return err
	}
	method, path := http.MethodPost, "/identity-provider/instances"
	if existing != nil {
		method, path = http.MethodPut, "/identity-provider/instances/"+url.PathEscape(idp.Alias)
	}
	status, body, err := d.admin(ctx, method, path, idp)
	if err != nil {
		return err
	}
	if status != http.StatusCreated && status != http.StatusNoContent && status != http.StatusOK {
		return keycloakError("save identity provider", status, body)
	}
	return nil
}

// DeleteIdentityProvider removes the provider; a missing one is not an error.
func (d *Directory) DeleteIdentityProvider(ctx context.Context, alias string) error {
	status, body, err := d.admin(ctx, http.MethodDelete, "/identity-provider/instances/"+url.PathEscape(alias), nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusNotFound && status != http.StatusOK {
		return keycloakError("delete identity provider", status, body)
	}
	return nil
}

// EnsureIdentityProviderMapper creates the mapper unless one with its name
// exists on the provider.
func (d *Directory) EnsureIdentityProviderMapper(ctx context.Context, m IdentityProviderMapper) error {
	base := "/identity-provider/instances/" + url.PathEscape(m.IdentityProviderAlias) + "/mappers"
	status, body, err := d.admin(ctx, http.MethodGet, base, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return keycloakError("list identity provider mappers", status, body)
	}
	var existing []IdentityProviderMapper
	if err := json.Unmarshal(body, &existing); err != nil {
		return err
	}
	for _, e := range existing {
		if e.Name == m.Name {
			return nil
		}
	}
	status, body, err = d.admin(ctx, http.MethodPost, base, m)
	if err != nil {
		return err
	}
	if status != http.StatusCreated && status != http.StatusNoContent {
		return keycloakError("create identity provider mapper", status, body)
	}
	return nil
}

// IdentityProviderClaim is the access-token claim that names the provider a
// login was brokered through. Keycloak records it as the user-session note
// `identity_provider`; EnsureIdentityProviderClaim maps that note into the
// login client's tokens so auth can bind a brokered login to its domains.
const IdentityProviderClaim = "identity_provider"

// EnsureIdentityProviderClaim adds the session-note mapper to the login
// client unless it is already there.
func (d *Directory) EnsureIdentityProviderClaim(ctx context.Context) error {
	status, body, err := d.admin(ctx, http.MethodGet, "/clients?clientId="+url.QueryEscape(d.cfg.LoginClientID), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return keycloakError("find login client", status, body)
	}
	var clients []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &clients); err != nil {
		return err
	}
	if len(clients) != 1 {
		return fmt.Errorf("keycloak: login client %q not found", d.cfg.LoginClientID)
	}
	base := "/clients/" + url.PathEscape(clients[0].ID) + "/protocol-mappers/models"
	status, body, err = d.admin(ctx, http.MethodGet, base, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return keycloakError("list login client mappers", status, body)
	}
	var mappers []struct {
		Name   string            `json:"name"`
		Config map[string]string `json:"config"`
	}
	if err := json.Unmarshal(body, &mappers); err != nil {
		return err
	}
	for _, m := range mappers {
		if m.Config["claim.name"] == IdentityProviderClaim {
			return nil
		}
	}
	status, body, err = d.admin(ctx, http.MethodPost, base, map[string]any{
		"name":           "tokamak identity provider",
		"protocol":       "openid-connect",
		"protocolMapper": "oidc-usersessionmodel-note-mapper",
		"config": map[string]string{
			"user.session.note":         "identity_provider",
			"claim.name":                IdentityProviderClaim,
			"jsonType.label":            "String",
			"access.token.claim":        "true",
			"id.token.claim":            "true",
			"introspection.token.claim": "true",
		},
	})
	if err != nil {
		return err
	}
	if status != http.StatusCreated && status != http.StatusNoContent {
		return keycloakError("create identity provider claim mapper", status, body)
	}
	return nil
}

// FederatedIdentities returns the aliases of the identity providers a realm
// user is linked to (the providers that brokered it). A missing user has none.
func (d *Directory) FederatedIdentities(ctx context.Context, userID string) ([]string, error) {
	status, body, err := d.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(userID)+"/federated-identity", nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, keycloakError("list federated identities", status, body)
	}
	var links []struct {
		IdentityProvider string `json:"identityProvider"`
	}
	if err := json.Unmarshal(body, &links); err != nil {
		return nil, err
	}
	aliases := make([]string, 0, len(links))
	for _, l := range links {
		aliases = append(aliases, l.IdentityProvider)
	}
	return aliases, nil
}

// UserAttribute returns the values of one attribute of a realm user. A
// missing user has none.
func (d *Directory) UserAttribute(ctx context.Context, userID, name string) ([]string, error) {
	status, body, err := d.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(userID), nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, keycloakError("get user", status, body)
	}
	var user struct {
		Attributes map[string][]string `json:"attributes"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return nil, err
	}
	return user.Attributes[name], nil
}

// UserProfileAttribute is a declared attribute of the realm's user profile.
type UserProfileAttribute struct {
	Name        string `json:"name"`
	Permissions struct {
		View []string `json:"view"`
		Edit []string `json:"edit"`
	} `json:"permissions"`
}

// UserProfileAttribute returns the realm user profile's declaration of name,
// or nil when the profile does not declare it. Keycloak silently drops an
// undeclared attribute written by a mapper.
func (d *Directory) UserProfileAttribute(ctx context.Context, name string) (*UserProfileAttribute, error) {
	status, body, err := d.admin(ctx, http.MethodGet, "/users/profile", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, keycloakError("get user profile", status, body)
	}
	var profile struct {
		Attributes []UserProfileAttribute `json:"attributes"`
	}
	if err := json.Unmarshal(body, &profile); err != nil {
		return nil, err
	}
	for i := range profile.Attributes {
		if profile.Attributes[i].Name == name {
			return &profile.Attributes[i], nil
		}
	}
	return nil, nil
}
