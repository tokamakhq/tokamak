package mcpgrant

import (
	"context"
	"errors"
	"time"
)

// Registration refusals (RFC 7591 §3.2.2).
var (
	ErrInvalidRedirectURI    = errors.New("invalid_redirect_uri")
	ErrInvalidClientMetadata = errors.New("invalid_client_metadata")
	// ErrInvalidClient is a client id in the registered shape with no
	// registration behind it: never registered, or cleaned up as unused.
	// OAuth reports it as invalid_client, which MCP clients answer by
	// registering again.
	ErrInvalidClient = errors.New("invalid_client")
)

// RegisteredClient is an MCP client that registered itself (RFC 7591). It is
// public: no secret, PKCE only. It is never verified; the consent page says so.
type RegisteredClient struct {
	ID           string
	Name         string
	RedirectURIs []string
	CreatedAt    time.Time
	LastUsedAt   *time.Time
}

// ClientStore persists registered MCP clients.
type ClientStore interface {
	CreateMCPClient(context.Context, RegisteredClient) error
	// MCPClient returns ErrNotFound for an unknown (or cleaned up) client.
	MCPClient(ctx context.Context, id string) (RegisteredClient, error)
	// TouchMCPClient records a use; false when the client no longer exists.
	TouchMCPClient(ctx context.Context, id string, now time.Time) (bool, error)
}
