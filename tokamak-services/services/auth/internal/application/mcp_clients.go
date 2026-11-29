package application

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"tokamak/auth/internal/domain/mcpgrant"
)

// RegisteredClientPrefix starts every dynamically registered MCP client id.
const RegisteredClientPrefix = "tmcp_client_"

const (
	maxRegisteredRedirects  = 10
	maxRegisteredRedirectLn = 2048
	maxClientNameRunes      = 100
)

// MCPRegistrationRequest is the RFC 7591 client metadata Tokamak reads.
// Unknown metadata is ignored, as the RFC asks.
type MCPRegistrationRequest struct {
	RedirectURIs []string `json:"redirect_uris"`
	ClientName   string   `json:"client_name"`
	// TokenEndpointAuthMethod stays raw so an explicit null or a non-string
	// is told apart from omission: only omission or "none" is accepted.
	TokenEndpointAuthMethod json.RawMessage `json:"token_endpoint_auth_method"`
	GrantTypes              []string        `json:"grant_types"`
	ResponseTypes           []string        `json:"response_types"`
}

// MCPRegistration is the RFC 7591 registration response.
type MCPRegistration struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// MCPClientInfo is what the consent page shows about a client. Verified
// clients are Tokamak's own CLI and the operator-configured ones; a
// self-registered client is never verified.
type MCPClientInfo struct {
	ClientID     string   `json:"client_id"`
	Name         string   `json:"name"`
	Verified     bool     `json:"verified"`
	RedirectURIs []string `json:"redirect_uris,omitempty"`
}

// ValidRegisteredClientID reports whether id has the shape Register issues.
func ValidRegisteredClientID(id string) bool {
	if !strings.HasPrefix(id, RegisteredClientPrefix) {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, RegisteredClientPrefix))
	return err == nil && len(decoded) == 16
}

// issuedGrantTypes is what every registered client gets: a code exchange
// always issues a refresh token, so registration says so (RFC 7591 §3.2.1
// lets the server replace the requested values).
var issuedGrantTypes = []string{"authorization_code", "refresh_token"}

// Register stores a public MCP client (RFC 7591). It accepts no secret
// (token_endpoint_auth_method none), only the code and refresh grants, and
// redirect URIs on https or http loopback. A client must ask for the code
// grant: it is the only way in, and refresh follows from it.
func (s *MCPService) Register(ctx context.Context, req MCPRegistrationRequest) (MCPRegistration, error) {
	if !s.Configured() {
		return MCPRegistration{}, mcpgrant.ErrUnavailable
	}
	if req.TokenEndpointAuthMethod != nil {
		var method string
		if json.Unmarshal(req.TokenEndpointAuthMethod, &method) != nil || method != "none" {
			return MCPRegistration{}, mcpgrant.ErrInvalidClientMetadata
		}
	}
	grantTypes, ok := registrationValues(req.GrantTypes, issuedGrantTypes, "authorization_code", "refresh_token")
	if !ok || !slices.Contains(grantTypes, "authorization_code") {
		return MCPRegistration{}, mcpgrant.ErrInvalidClientMetadata
	}
	responseTypes, ok := registrationValues(req.ResponseTypes, []string{"code"}, "code")
	if !ok {
		return MCPRegistration{}, mcpgrant.ErrInvalidClientMetadata
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRegisteredRedirects {
		return MCPRegistration{}, mcpgrant.ErrInvalidRedirectURI
	}
	for _, raw := range req.RedirectURIs {
		if !validRegisteredRedirect(raw) {
			return MCPRegistration{}, mcpgrant.ErrInvalidRedirectURI
		}
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return MCPRegistration{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	client := mcpgrant.RegisteredClient{ID: RegisteredClientPrefix + base64.RawURLEncoding.EncodeToString(random[:]), Name: CleanClientName(req.ClientName), RedirectURIs: append([]string(nil), req.RedirectURIs...), CreatedAt: now}
	if err := s.store.CreateMCPClient(ctx, client); err != nil {
		return MCPRegistration{}, err
	}
	return MCPRegistration{ClientID: client.ID, ClientIDIssuedAt: now.Unix(), ClientName: client.Name, RedirectURIs: client.RedirectURIs, GrantTypes: append([]string(nil), issuedGrantTypes...), ResponseTypes: responseTypes, TokenEndpointAuthMethod: "none"}, nil
}

// Client describes a client for the consent page. Unknown clients are
// ErrNotFound.
func (s *MCPService) Client(ctx context.Context, clientID string) (MCPClientInfo, error) {
	if !s.Configured() {
		return MCPClientInfo{}, mcpgrant.ErrUnavailable
	}
	if clientID == "tokamak-cli" {
		return MCPClientInfo{ClientID: clientID, Name: "Tokamak CLI", Verified: true}, nil
	}
	for _, client := range s.config.Clients {
		if client.ID == clientID {
			return MCPClientInfo{ClientID: clientID, Name: clientID, Verified: true, RedirectURIs: client.RedirectURIs}, nil
		}
	}
	if !s.registeredClient(clientID) {
		return MCPClientInfo{}, mcpgrant.ErrNotFound
	}
	client, err := s.store.MCPClient(ctx, clientID)
	if err != nil {
		return MCPClientInfo{}, err
	}
	return MCPClientInfo{ClientID: client.ID, Name: client.Name, RedirectURIs: client.RedirectURIs}, nil
}

// CleanClientName trims a self-declared client name, drops control and
// formatting characters (bidi overrides included), and keeps at most 100
// characters. The consent page renders it as text only.
func CleanClientName(name string) string {
	if !utf8.ValidString(name) {
		name = strings.ToValidUTF8(name, "")
	}
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if utf8.RuneCountInString(cleaned) > maxClientNameRunes {
		cleaned = strings.TrimSpace(string([]rune(cleaned)[:maxClientNameRunes]))
	}
	return cleaned
}

// registrationValues checks a metadata list against the allowed values,
// defaulting when the client sent none, and drops duplicates.
func registrationValues(values, defaults []string, allowed ...string) ([]string, bool) {
	if len(values) == 0 {
		return defaults, true
	}
	if len(values) > len(allowed)*2 {
		return nil, false
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		found := false
		for _, candidate := range allowed {
			found = found || value == candidate
		}
		if !found {
			return nil, false
		}
		duplicate := false
		for _, existing := range out {
			duplicate = duplicate || existing == value
		}
		if !duplicate {
			out = append(out, value)
		}
	}
	return out, true
}

// loopbackHost reports an http loopback host (RFC 8252 §7.3).
func loopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

// mcpResponseParameters are the names Tokamak adds to a redirect URI's query
// (RFC 6749 §4.1.2, RFC 9207). A registered query may not use them, so the
// callback can never carry two values for one of them.
var mcpResponseParameters = []string{"code", "state", "iss", "error", "error_description", "error_uri"}

// registeredHostPattern is an ASCII DNS name or IPv4 address: what a
// browser's URL parser keeps as written, so the consent page reads the same
// host auth registered. Internationalized names register in punycode.
var registeredHostPattern = regexp.MustCompile(`^[A-Za-z0-9_](?:[A-Za-z0-9_.-]*[A-Za-z0-9_])?$`)

// validRedirectHost admits a host the consent page's browser URL parser
// accepts unchanged: an ASCII name, or a bracketed IPv6 literal with no zone.
func validRedirectHost(parsed *url.URL) bool {
	host := parsed.Hostname()
	if strings.HasPrefix(parsed.Host, "[") {
		ip := net.ParseIP(host)
		return ip != nil && strings.Contains(host, ":") && !strings.Contains(host, "%")
	}
	return registeredHostPattern.MatchString(host) && !strings.Contains(parsed.Host, "%")
}

// validRegisteredRedirect admits https with a host, or http on a loopback
// host; no userinfo or fragment, no custom scheme. A query is kept as
// registered and must parse and avoid the response parameter names.
func validRegisteredRedirect(raw string) bool {
	if raw == "" || len(raw) > maxRegisteredRedirectLn || strings.ContainsAny(raw, " \t\r\n\\") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(raw, "#") || !validRedirectHost(parsed) {
		return false
	}
	if parsed.RawQuery != "" {
		query, err := url.ParseQuery(parsed.RawQuery)
		if err != nil {
			return false
		}
		for _, name := range mcpResponseParameters {
			if _, taken := query[name]; taken {
				return false
			}
		}
	}
	if port := parsed.Port(); port != "" {
		if number, err := strconv.Atoi(port); err != nil || number <= 0 || number > 65535 {
			return false
		}
	}
	switch parsed.Scheme {
	case "https":
		return true
	case "http":
		return loopbackHost(parsed.Hostname())
	}
	return false
}

// loopbackRedirectMatches lets a native client's loopback redirect use any
// port (RFC 8252 §7.3): scheme, host, path and query must equal the
// registered URI.
func loopbackRedirectMatches(registered string, candidate *url.URL) bool {
	want, err := url.Parse(registered)
	if err != nil || want.Scheme != "http" || !loopbackHost(want.Hostname()) {
		return false
	}
	if candidate.Scheme != "http" || !strings.EqualFold(candidate.Hostname(), want.Hostname()) || candidate.EscapedPath() != want.EscapedPath() || candidate.RawQuery != want.RawQuery || candidate.ForceQuery != want.ForceQuery {
		return false
	}
	if port := candidate.Port(); port != "" {
		number, err := strconv.Atoi(port)
		return err == nil && number > 0 && number <= 65535
	}
	return true
}
