package application

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/contract/insightsaccess"
)

// mcpClientStore keeps registered clients in memory; every other store
// method panics (nil embedded Store), so a test touching one fails loudly.
type mcpClientStore struct {
	mcpgrant.Store
	mu      sync.Mutex
	clients map[string]mcpgrant.RegisteredClient
}

func (s *mcpClientStore) CreateMCPClient(_ context.Context, client mcpgrant.RegisteredClient) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients == nil {
		s.clients = map[string]mcpgrant.RegisteredClient{}
	}
	s.clients[client.ID] = client
	return nil
}

func (s *mcpClientStore) MCPClient(_ context.Context, id string) (mcpgrant.RegisteredClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	client, ok := s.clients[id]
	if !ok {
		return client, mcpgrant.ErrNotFound
	}
	return client, nil
}

func (s *mcpClientStore) TouchMCPClient(_ context.Context, id string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	client, ok := s.clients[id]
	if ok {
		client.LastUsedAt = &now
		s.clients[id] = client
	}
	return ok, nil
}

func registrationService(t *testing.T) (*MCPService, *mcpClientStore) {
	t.Helper()
	store := &mcpClientStore{}
	service, err := NewMCPService(store, MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test", Clients: []MCPClient{{ID: "configured", RedirectURIs: []string{"https://configured.example.test/cb"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return service, store
}

func TestMCPRegisterAcceptsPublicClients(t *testing.T) {
	service, store := registrationService(t)
	registration, err := service.Register(context.Background(), MCPRegistrationRequest{
		ClientName:              "  Claude\u202e Code\n (laptop) ",
		RedirectURIs:            []string{"http://localhost:53682/callback", "https://client.example.test/oauth/callback", "http://[::1]/cb", "http://127.0.0.1:8080/cb", "https://client.example.test/callback?integration=tokamak"},
		TokenEndpointAuthMethod: json.RawMessage(`"none"`),
		GrantTypes:              []string{"authorization_code", "refresh_token", "refresh_token"},
		ResponseTypes:           []string{"code"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ValidRegisteredClientID(registration.ClientID) || !strings.HasPrefix(registration.ClientID, "tmcp_client_") {
		t.Fatalf("client id %q", registration.ClientID)
	}
	if registration.ClientName != "Claude Code (laptop)" || registration.TokenEndpointAuthMethod != "none" || registration.ClientIDIssuedAt == 0 {
		t.Fatalf("registration %+v", registration)
	}
	if len(registration.GrantTypes) != 2 || len(registration.RedirectURIs) != 5 || registration.RedirectURIs[4] != "https://client.example.test/callback?integration=tokamak" {
		t.Fatalf("echoed metadata %+v", registration)
	}
	if _, ok := store.clients[registration.ClientID]; !ok {
		t.Fatal("registration not stored")
	}
	defaults, err := service.Register(context.Background(), MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil || defaults.ClientName != "" || strings.Join(defaults.GrantTypes, " ") != "authorization_code refresh_token" || defaults.ResponseTypes[0] != "code" {
		t.Fatalf("defaults %+v %v", defaults, err)
	}
	long, err := service.Register(context.Background(), MCPRegistrationRequest{ClientName: strings.Repeat("é", 150), RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil || len([]rune(long.ClientName)) != 100 {
		t.Fatalf("long name %d %v", len([]rune(long.ClientName)), err)
	}
}

func TestMCPRegisterRefusesUnsafeClients(t *testing.T) {
	service, store := registrationService(t)
	eleven := make([]string, 11)
	for i := range eleven {
		eleven[i] = "http://127.0.0.1/cb"
	}
	for name, test := range map[string]struct {
		request MCPRegistrationRequest
		want    error
	}{
		"confidential post":    {MCPRegistrationRequest{TokenEndpointAuthMethod: json.RawMessage(`"client_secret_post"`), RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"confidential basic":   {MCPRegistrationRequest{TokenEndpointAuthMethod: json.RawMessage(`"client_secret_basic"`), RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"null auth method":     {MCPRegistrationRequest{TokenEndpointAuthMethod: json.RawMessage(`null`), RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"numeric auth method":  {MCPRegistrationRequest{TokenEndpointAuthMethod: json.RawMessage(`0`), RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"refresh grant only":   {MCPRegistrationRequest{GrantTypes: []string{"refresh_token"}, RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"bracketed name host":  {MCPRegistrationRequest{RedirectURIs: []string{"https://[example.test]/callback"}}, mcpgrant.ErrInvalidRedirectURI},
		"bracketed IPv4 host":  {MCPRegistrationRequest{RedirectURIs: []string{"https://[127.0.0.1]/callback"}}, mcpgrant.ErrInvalidRedirectURI},
		"IPv6 zone":            {MCPRegistrationRequest{RedirectURIs: []string{"http://[::1%25en0]/callback"}}, mcpgrant.ErrInvalidRedirectURI},
		"host with sub-delims": {MCPRegistrationRequest{RedirectURIs: []string{"https://a!b.example.test/callback"}}, mcpgrant.ErrInvalidRedirectURI},
		"implicit grant":       {MCPRegistrationRequest{GrantTypes: []string{"implicit"}, RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"client credentials":   {MCPRegistrationRequest{GrantTypes: []string{"authorization_code", "client_credentials"}, RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"token response":       {MCPRegistrationRequest{ResponseTypes: []string{"token"}, RedirectURIs: []string{"http://127.0.0.1/cb"}}, mcpgrant.ErrInvalidClientMetadata},
		"no redirect":          {MCPRegistrationRequest{}, mcpgrant.ErrInvalidRedirectURI},
		"eleven redirects":     {MCPRegistrationRequest{RedirectURIs: eleven}, mcpgrant.ErrInvalidRedirectURI},
		"custom scheme":        {MCPRegistrationRequest{RedirectURIs: []string{"cursor://anysphere.cursor-mcp/oauth/callback"}}, mcpgrant.ErrInvalidRedirectURI},
		"non-loopback http":    {MCPRegistrationRequest{RedirectURIs: []string{"http://client.example.test/cb"}}, mcpgrant.ErrInvalidRedirectURI},
		"loopback lookalike":   {MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1.evil.test/cb"}}, mcpgrant.ErrInvalidRedirectURI},
		"userinfo":             {MCPRegistrationRequest{RedirectURIs: []string{"https://user@client.example.test/cb"}}, mcpgrant.ErrInvalidRedirectURI},
		"fragment":             {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb#x"}}, mcpgrant.ErrInvalidRedirectURI},
		"empty fragment":       {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb#"}}, mcpgrant.ErrInvalidRedirectURI},
		"empty query":          {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb?"}}, mcpgrant.ErrInvalidRedirectURI},
		"malformed query":      {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb?a=%zz"}}, mcpgrant.ErrInvalidRedirectURI},
		"query names code":     {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb?code=x"}}, mcpgrant.ErrInvalidRedirectURI},
		"query names state":    {MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb?next=1&state="}}, mcpgrant.ErrInvalidRedirectURI},
		"query names iss":      {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb?iss=https://evil.test"}}, mcpgrant.ErrInvalidRedirectURI},
		"query names error":    {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/cb?error=access_denied"}}, mcpgrant.ErrInvalidRedirectURI},
		"javascript":           {MCPRegistrationRequest{RedirectURIs: []string{"javascript:alert(1)"}}, mcpgrant.ErrInvalidRedirectURI},
		"relative":             {MCPRegistrationRequest{RedirectURIs: []string{"/callback"}}, mcpgrant.ErrInvalidRedirectURI},
		"one bad among good":   {MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb", "ftp://client.example.test/cb"}}, mcpgrant.ErrInvalidRedirectURI},
		"too long":             {MCPRegistrationRequest{RedirectURIs: []string{"https://client.example.test/" + strings.Repeat("a", 2100)}}, mcpgrant.ErrInvalidRedirectURI},
		"https without a host": {MCPRegistrationRequest{RedirectURIs: []string{"https:///cb"}}, mcpgrant.ErrInvalidRedirectURI},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := service.Register(context.Background(), test.request); !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
		})
	}
	if len(store.clients) != 0 {
		t.Fatalf("refused registrations stored: %d", len(store.clients))
	}
}

func TestMCPRegisteredClientRedirectMatching(t *testing.T) {
	service, _ := registrationService(t)
	registration, err := service.Register(context.Background(), MCPRegistrationRequest{RedirectURIs: []string{"http://localhost:53682/callback", "https://client.example.test/oauth/callback", "http://127.0.0.1/cb", "https://client.example.test/callback?integration=tokamak", "http://127.0.0.1/q?x=1"}})
	if err != nil {
		t.Fatal(err)
	}
	request := MCPAuthorizeRequest{ClientID: registration.ClientID, ResponseType: "code", CodeChallenge: strings.Repeat("A", 43), CodeChallengeMethod: "S256", Resource: service.Resource(), Scope: insightsaccess.UsageRead, State: strings.Repeat("s", 32)}
	for redirect, want := range map[string]bool{
		"http://localhost:53682/callback":                 true,
		"http://localhost:61000/callback":                 true, // RFC 8252 §7.3: any loopback port
		"http://localhost/callback":                       true,
		"http://127.0.0.1:4242/cb":                        true,
		"https://client.example.test/oauth/callback":      true,
		"http://127.0.0.1:53682/callback":                 false, // host must match the registration
		"http://localhost:53682/other":                    false,
		"http://localhost:53682/callback?x=1":             false,
		"http://localhost:53682/callback#x":               false,
		"http://user@localhost:53682/callback":            false,
		"https://localhost:53682/callback":                false,
		"https://client.example.test:8443/oauth/callback": false, // non-loopback is exact
		"https://client.example.test/oauth/callback/":     false,
		"https://evil.example.test/oauth/callback":        false,
		// A registered query is part of the URI: exact over https, and
		// over loopback only the port may differ.
		"https://client.example.test/callback?integration=tokamak":  true,
		"https://client.example.test/callback?integration=other":    false,
		"https://client.example.test/callback":                      false,
		"https://client.example.test/callback?integration=tokamak&": false,
		"http://127.0.0.1:5000/q?x=1":                               true,
		"http://127.0.0.1:5000/q?x=2":                               false,
		"http://127.0.0.1:5000/q":                                   false,
		"http://127.0.0.1:5000/q?":                                  false,
	} {
		request.RedirectURI = redirect
		err := service.ValidateAuthorization(context.Background(), request)
		if (err == nil) != want {
			t.Errorf("%s: err=%v, want accepted=%v", redirect, err, want)
		}
	}
	// An unknown (or cleaned up) registration is invalid_client, so the
	// client registers again; never unavailable or a bare invalid_request.
	request.ClientID, request.RedirectURI = RegisteredClientPrefix+"AAAAAAAAAAAAAAAAAAAAAA", "http://localhost:53682/callback"
	if err := service.ValidateAuthorization(context.Background(), request); !errors.Is(err, mcpgrant.ErrInvalidClient) {
		t.Fatalf("unknown client: %v", err)
	}
	// Configured clients stay exact-match and never loopback-relaxed.
	request.ClientID, request.RedirectURI = "configured", "https://configured.example.test/cb"
	if err := service.ValidateAuthorization(context.Background(), request); err != nil {
		t.Fatalf("configured client: %v", err)
	}
}

func TestMCPClientInfo(t *testing.T) {
	service, _ := registrationService(t)
	registration, err := service.Register(context.Background(), MCPRegistrationRequest{ClientName: "Cursor", RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]MCPClientInfo{
		"tokamak-cli":         {ClientID: "tokamak-cli", Name: "Tokamak CLI", Verified: true},
		"configured":          {ClientID: "configured", Name: "configured", Verified: true},
		registration.ClientID: {ClientID: registration.ClientID, Name: "Cursor", Verified: false},
	} {
		got, err := service.Client(context.Background(), id)
		if err != nil || got.ClientID != want.ClientID || got.Name != want.Name || got.Verified != want.Verified {
			t.Fatalf("%s: %+v %v", id, got, err)
		}
	}
	for _, id := range []string{"unknown", RegisteredClientPrefix + "AAAAAAAAAAAAAAAAAAAAAA"} {
		if _, err := service.Client(context.Background(), id); !errors.Is(err, mcpgrant.ErrNotFound) {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

// grantStore adds what approval needs to the client store and records which
// clients approval touched.
type grantStore struct {
	mcpClientStore
	grants  []mcpgrant.Grant
	touched []string
	// createErr refuses approval the way the Postgres store does (cap,
	// membership, MCP switched off) before anything is recorded.
	createErr error
}

func (s *grantStore) TouchMCPClient(ctx context.Context, id string, now time.Time) (bool, error) {
	s.touched = append(s.touched, id)
	return s.mcpClientStore.TouchMCPClient(ctx, id, now)
}

func (s *grantStore) MCPOrganizationSettings(_ context.Context, _, orgID int64) (mcpgrant.OrganizationSettings, error) {
	return mcpgrant.OrganizationSettings{OrganizationID: orgID, Enabled: true}, nil
}

// CreateMCPGrant records a registered client's use with the grant, as the
// Postgres store does in one transaction.
func (s *grantStore) CreateMCPGrant(ctx context.Context, grant mcpgrant.Grant) error {
	if s.createErr != nil {
		return s.createErr
	}
	if grant.RegisteredClient {
		if live, err := s.TouchMCPClient(ctx, grant.ClientID, grant.CreatedAt); err != nil {
			return err
		} else if !live {
			return mcpgrant.ErrInvalidClient
		}
	}
	s.grants = append(s.grants, grant)
	return nil
}

// ExchangeMCPGrant redeems a code the fake issued; PKCE and expiry are the
// Postgres store's job and tested there.
func (s *grantStore) ExchangeMCPGrant(_ context.Context, exchange mcpgrant.Exchange, _ mcpgrant.Tokens) (mcpgrant.Grant, error) {
	for _, grant := range s.grants {
		if grant.CodeHash == exchange.Hash && grant.ClientID == exchange.ClientID {
			return grant, nil
		}
	}
	return mcpgrant.Grant{}, mcpgrant.ErrInvalidGrant
}

// exchangeCallback redeems the code in an approval callback.
func exchangeCallback(t *testing.T, service *MCPService, request MCPAuthorizeRequest, callback string) {
	t.Helper()
	parsed, err := url.Parse(callback)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Exchange(context.Background(), MCPTokenRequest{GrantType: "authorization_code", ClientID: request.ClientID, Resource: request.Resource, Code: parsed.Query().Get("code"), RedirectURI: request.RedirectURI, CodeVerifier: strings.Repeat("v", 64)}); err != nil {
		t.Fatalf("exchange for %s: %v", request.ClientID, err)
	}
}

// A client an operator configured keeps its configured rules even when its id
// has the shape Register issues: neither approval nor token exchange looks for
// or touches a registration. A registered client's exchange does record use.
func TestMCPConfiguredClientInRegisteredNamespace(t *testing.T) {
	configuredID := RegisteredClientPrefix + "Q29uZmlndXJlZENsaWVudA"
	if !ValidRegisteredClientID(configuredID) {
		t.Fatalf("test id %q is not in the registered namespace", configuredID)
	}
	store := &grantStore{}
	service, err := NewMCPService(store, MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test", Clients: []MCPClient{{ID: configuredID, RedirectURIs: []string{"https://configured.example.test/cb"}}}})
	if err != nil {
		t.Fatal(err)
	}
	request := MCPAuthorizeRequest{ClientID: configuredID, RedirectURI: "https://configured.example.test/cb", ResponseType: "code", CodeChallenge: strings.Repeat("A", 43), CodeChallengeMethod: "S256", Resource: service.Resource(), Scope: insightsaccess.UsageRead, State: strings.Repeat("s", 32), OrganizationID: 7}
	if err := service.ValidateAuthorization(context.Background(), request); err != nil {
		t.Fatalf("validation: %v", err)
	}
	callback, err := service.Authorize(context.Background(), 1, request)
	if err != nil {
		t.Fatalf("approval: %v", err)
	}
	if len(store.grants) != 1 || len(store.touched) != 0 {
		t.Fatalf("grants=%d touched=%v", len(store.grants), store.touched)
	}
	exchangeCallback(t, service, request, callback)
	if len(store.touched) != 0 {
		t.Fatalf("configured client exchange touched the registry: %v", store.touched)
	}
	info, err := service.Client(context.Background(), configuredID)
	if err != nil || !info.Verified {
		t.Fatalf("client info %+v %v", info, err)
	}

	// Control: a registered client's exchange records its use.
	registration, err := service.Register(context.Background(), MCPRegistrationRequest{RedirectURIs: []string{"https://registered.example.test/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	registered := request
	registered.ClientID, registered.RedirectURI = registration.ClientID, "https://registered.example.test/cb"
	callback, err = service.Authorize(context.Background(), 1, registered)
	if err != nil {
		t.Fatalf("registered approval: %v", err)
	}
	touchedBefore := len(store.touched)
	exchangeCallback(t, service, registered, callback)
	if len(store.touched) != touchedBefore+1 || store.touched[len(store.touched)-1] != registration.ClientID {
		t.Fatalf("registered client exchange did not record use: %v", store.touched)
	}
	if client, err := store.MCPClient(context.Background(), registration.ClientID); err != nil || client.LastUsedAt == nil {
		t.Fatalf("registered client last use %+v %v", client, err)
	}
}

// A registered query reaches the client byte for byte, with the response
// parameters after it; approval and denial build the callback alike.
func TestMCPCallbackKeepsRegisteredQuery(t *testing.T) {
	store := &grantStore{}
	service, err := NewMCPService(store, MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	registered := "https://client.example.test/callback?integration=tokamak&b=%2F"
	registration, err := service.Register(context.Background(), MCPRegistrationRequest{RedirectURIs: []string{registered}})
	if err != nil {
		t.Fatal(err)
	}
	request := MCPAuthorizeRequest{ClientID: registration.ClientID, RedirectURI: registered, ResponseType: "code", CodeChallenge: strings.Repeat("A", 43), CodeChallengeMethod: "S256", Resource: service.Resource(), Scope: insightsaccess.UsageRead, State: strings.Repeat("s", 32), OrganizationID: 7}
	redirect, err := service.Authorize(context.Background(), 1, request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(redirect, registered+"&") {
		t.Fatalf("registered query not kept: %s", redirect)
	}
	parsed, _ := url.Parse(redirect)
	query := parsed.Query()
	if query.Get("integration") != "tokamak" || query.Get("b") != "/" || !strings.HasPrefix(query.Get("code"), "tmcp_code_") || query.Get("state") != request.State || query.Get("iss") != "https://api.example.test" || len(query["code"]) != 1 {
		t.Fatalf("callback query %v", query)
	}
	denied := MCPCallback(registered, url.Values{"error": {"access_denied"}, "state": {request.State}})
	if !strings.HasPrefix(denied, registered+"&") || !strings.Contains(denied, "error=access_denied") {
		t.Fatalf("denial callback %s", denied)
	}
	if got := MCPCallback("http://127.0.0.1:4242/callback", url.Values{"code": {"c"}}); got != "http://127.0.0.1:4242/callback?code=c" {
		t.Fatalf("no registered query: %s", got)
	}
}

// A client that names no scope asks for usage and insights, never summaries;
// a scope that is present is validated as sent.
func TestMCPAuthorizeDefaultsAnAbsentScope(t *testing.T) {
	store := &grantStore{}
	service, err := NewMCPService(store, MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test", Clients: []MCPClient{{ID: "configured", RedirectURIs: []string{"https://configured.example.test/cb"}}}})
	if err != nil {
		t.Fatal(err)
	}
	request := MCPAuthorizeRequest{ClientID: "configured", RedirectURI: "https://configured.example.test/cb", ResponseType: "code", CodeChallenge: strings.Repeat("A", 43), CodeChallengeMethod: "S256", Resource: service.Resource(), State: strings.Repeat("s", 32), OrganizationID: 7}
	for _, scope := range []string{"", "   "} {
		request.Scope = scope
		if err := service.ValidateAuthorization(context.Background(), request); err != nil {
			t.Fatalf("scope %q: %v", scope, err)
		}
		if _, err := service.Authorize(context.Background(), 1, request); err != nil {
			t.Fatalf("approve scope %q: %v", scope, err)
		}
	}
	for _, grant := range store.grants {
		if strings.Join(grant.Scopes, " ") != insightsaccess.UsageRead+" "+insightsaccess.InsightsRead {
			t.Fatalf("default scopes %v", grant.Scopes)
		}
	}
	for _, scope := range []string{"tokamak.unknown", insightsaccess.UsageRead + " admin"} {
		request.Scope = scope
		if err := service.ValidateAuthorization(context.Background(), request); !errors.Is(err, mcpgrant.ErrInvalidRequest) {
			t.Fatalf("scope %q: %v", scope, err)
		}
	}
}

// A refused approval does not count as a use: the registration keeps the
// one-day unused retention. A registration that expired is invalid_client on
// approval and on refresh, so the client registers again.
func TestMCPRegisteredClientUseAndExpiry(t *testing.T) {
	store := &grantStore{createErr: mcpgrant.ErrConnectionLimit}
	service, err := NewMCPService(store, MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	registration, err := service.Register(context.Background(), MCPRegistrationRequest{RedirectURIs: []string{"https://registered.example.test/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	request := MCPAuthorizeRequest{ClientID: registration.ClientID, RedirectURI: "https://registered.example.test/cb", ResponseType: "code", CodeChallenge: strings.Repeat("A", 43), CodeChallengeMethod: "S256", Resource: service.Resource(), Scope: insightsaccess.UsageRead, State: strings.Repeat("s", 32), OrganizationID: 7}
	if _, err := service.Authorize(context.Background(), 1, request); !errors.Is(err, mcpgrant.ErrConnectionLimit) {
		t.Fatalf("refused approval: %v", err)
	}
	if client, err := store.MCPClient(context.Background(), registration.ClientID); err != nil || client.LastUsedAt != nil || len(store.touched) != 0 {
		t.Fatalf("refused approval recorded a use: %+v touched=%v err=%v", client.LastUsedAt, store.touched, err)
	}
	store.createErr = nil
	if _, err := service.Authorize(context.Background(), 1, request); err != nil {
		t.Fatalf("approval: %v", err)
	}
	if client, err := store.MCPClient(context.Background(), registration.ClientID); err != nil || client.LastUsedAt == nil {
		t.Fatalf("approval did not record a use: %+v %v", client, err)
	}

	delete(store.clients, registration.ClientID)
	if err := service.ValidateAuthorization(context.Background(), request); !errors.Is(err, mcpgrant.ErrInvalidClient) {
		t.Fatalf("expired client authorize: %v", err)
	}
	if _, err := service.Exchange(context.Background(), MCPTokenRequest{GrantType: "refresh_token", ClientID: registration.ClientID, Resource: service.Resource(), RefreshToken: "tmcp_refresh_" + strings.Repeat("r", 43)}); !errors.Is(err, mcpgrant.ErrInvalidClient) {
		t.Fatalf("expired client refresh: %v", err)
	}
	if _, err := service.Exchange(context.Background(), MCPTokenRequest{GrantType: "authorization_code", ClientID: registration.ClientID, Resource: service.Resource(), Code: "tmcp_code_" + strings.Repeat("c", 43), RedirectURI: request.RedirectURI, CodeVerifier: strings.Repeat("v", 64)}); !errors.Is(err, mcpgrant.ErrInvalidClient) {
		t.Fatalf("expired client code exchange: %v", err)
	}
}
