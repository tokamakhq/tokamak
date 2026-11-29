// Package capturecap is an agent's own data-capture ceiling (auth
// service_accounts.capture_mode). It travels from auth through the gateway's
// delegation JWT (tokamak.principal.capture_cap) to core, where it can only
// LOWER what the organization's capture policy would record: Off records
// nothing, MetadataOnly keeps no prompt or response content, Inherit leaves the
// organization's decision alone. No request header or tag can raise it.
package capturecap

import "strings"

// Cap is one agent's capture ceiling.
type Cap string

const (
	// Inherit follows the organization's capture policy. It is the column
	// default and is never minted: an absent claim means Inherit.
	Inherit Cap = "inherit"
	// MetadataOnly keeps identity, model, tags, tokens, timing and status, but
	// no prompt or response content, even when the organization records full.
	MetadataOnly Cap = "metadata_only"
	// Off records nothing about the agent's requests.
	Off Cap = "off"
)

// Parse reads a stored or requested value. An empty string is Inherit; any
// other unknown value is refused.
func Parse(raw string) (Cap, bool) {
	switch Cap(strings.ToLower(strings.TrimSpace(raw))) {
	case "", Inherit:
		return Inherit, true
	case MetadataOnly:
		return MetadataOnly, true
	case Off:
		return Off, true
	}
	return "", false
}

// OrInherit is the stored value for a ceiling: the zero value is the column
// default, inherit.
func (c Cap) OrInherit() Cap {
	if c == "" {
		return Inherit
	}
	return c
}

// Stored is the column value for a ceiling: OrInherit as text.
func (c Cap) Stored() string { return string(c.OrInherit()) }

// Claim is the value minted into the delegation JWT: empty for Inherit, so a
// token for an agent that lowers nothing carries no claim at all.
func (c Cap) Claim() string {
	if c == MetadataOnly || c == Off {
		return string(c)
	}
	return ""
}

// FromClaim reads a verified claim. An unknown value (version skew, or a
// newer minter) resolves to Off: a ceiling that cannot be understood must not
// be read as "record everything".
func FromClaim(raw string) Cap {
	if strings.TrimSpace(raw) == "" {
		return Inherit
	}
	if c, ok := Parse(raw); ok {
		return c
	}
	return Off
}
