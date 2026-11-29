// Package agentattr is the shared vocabulary for API-key AGENT CLASSIFICATION:
// the manual label a key owner gives a credential to say which tool is
// expected to call through it (Claude Code, Codex, OpenCode, or a custom
// name such as "Support assistant").
//
// It is a product label, not a detected client. Assigning an agent grants no
// permission, creates no runtime agent, and never changes the payer, key
// class, team binding, forwarded request body, routing, pricing or settlement.
// Auth is the only writer (it owns api_keys); the gateway mints the values
// into the delegation JWT; core persists them on the usage fact at request
// time so historical attribution stays exactly what was observed.
//
// Two identities matter here and they are deliberately distinct:
//
//   - the DISPLAY label ("Support assistant"), trimmed and whitespace-folded but
//     otherwise kept as the owner typed it;
//   - the GROUPING identity (Identity), an opaque, stable, SQL-safe key that
//     analytics groups and filters on. Built-in types group on the type name;
//     a custom name groups on a hash of its normalised form, so "Support
//     Assistant" and "support  assistant" are one agent while a custom agent
//     named "Codex" stays distinct from the built-in codex type.
package agentattr

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Type is a bounded agent type identifier. The catalog is a product choice.
type Type string

const (
	TypeClaudeCode Type = "claude_code"
	TypeCodex      Type = "codex"
	TypeOpenCode   Type = "opencode"
	TypeCustom     Type = "custom"
)

// MaxLabelRunes bounds a custom label. Long enough for "Support assistant
// (EU escalations)", short enough to read in a table cell.
const MaxLabelRunes = 60

// Unassigned is the analytics filter/breakdown key for usage recorded with no
// agent assignment, matching the "none" vocabulary the other dimensions use.
const Unassigned = "none"

// customIdentityHexLen is how many hex characters of the label digest form a
// custom identity. 64 bits is far more than the cardinality of agent names in
// one organization can collide on, and it keeps the key short in URLs.
const customIdentityHexLen = 16

var (
	// ErrInvalidType is returned for an agent type outside the catalog.
	ErrInvalidType = errors.New("agent_type must be one of claude_code, codex, opencode, custom")
	// ErrLabelRequired is returned when a custom agent has no name.
	ErrLabelRequired = errors.New("agent_label is required for a custom agent")
	// ErrLabelNotAllowed is returned when a built-in type carries a label.
	ErrLabelNotAllowed = errors.New("agent_label is only accepted with agent_type custom")
	// ErrLabelInvalid is returned when a label is too long or carries control characters.
	ErrLabelInvalid = errors.New("agent_label must be 1-60 printable characters")
)

var identityShape = regexp.MustCompile(`^(claude_code|codex|opencode|custom:[0-9a-f]{16})$`)

// BuiltinTypes lists the non-custom catalog entries in display order.
func BuiltinTypes() []Type {
	return []Type{TypeClaudeCode, TypeCodex, TypeOpenCode}
}

// ParseType accepts the wire vocabulary (case-insensitive, trimmed). An empty
// value is "unassigned" and is reported as ok with an empty Type, so callers
// can distinguish "omitted" from "wrong".
func ParseType(raw string) (Type, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch Type(v) {
	case "":
		return "", true
	case TypeClaudeCode, TypeCodex, TypeOpenCode, TypeCustom:
		return Type(v), true
	}
	return "", false
}

// DisplayName is the catalog's human label for a built-in type, or the custom
// label itself.
func DisplayName(t Type, label string) string {
	switch t {
	case TypeClaudeCode:
		return "Claude Code"
	case TypeCodex:
		return "Codex"
	case TypeOpenCode:
		return "OpenCode"
	case TypeCustom:
		return label
	}
	return ""
}

// NormalizeLabel folds a custom label for STORAGE and DISPLAY: surrounding
// whitespace is trimmed, internal whitespace runs collapse to one space, and
// the result must be 1..MaxLabelRunes printable runes. Casing is preserved so
// the owner sees the name they typed. Control characters are refused rather
// than stripped so a pasted secret or prompt fragment cannot pass as a name.
func NormalizeLabel(raw string) (string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return "", ErrLabelRequired
	}
	label := strings.Join(fields, " ")
	if utf8.RuneCountInString(label) > MaxLabelRunes {
		return "", ErrLabelInvalid
	}
	for _, r := range label {
		if unicode.IsControl(r) || !utf8.ValidRune(r) {
			return "", ErrLabelInvalid
		}
	}
	return label, nil
}

// Normalize validates an (agent_type, agent_label) pair as a WRITE and
// returns the canonical type, the display label and the grouping identity.
// An empty type is the unassigned state and returns three empty strings.
func Normalize(rawType, rawLabel string) (Type, string, string, error) {
	t, ok := ParseType(rawType)
	if !ok {
		return "", "", "", ErrInvalidType
	}
	if t == "" {
		if strings.TrimSpace(rawLabel) != "" {
			return "", "", "", ErrLabelNotAllowed
		}
		return "", "", "", nil
	}
	if t != TypeCustom {
		if strings.TrimSpace(rawLabel) != "" {
			return "", "", "", ErrLabelNotAllowed
		}
		return t, "", Identity(t, ""), nil
	}
	label, err := NormalizeLabel(rawLabel)
	if err != nil {
		return "", "", "", err
	}
	return t, label, Identity(t, label), nil
}

// Identity is the stable grouping key for a classification. Built-in types
// are their own identity. A custom label is folded with Unicode NFKC and
// lower-cased before hashing, so visually equivalent spellings group
// together, and the digest keeps the key opaque and SQL-safe (hex only).
//
// The identity is intentionally NOT organization-qualified: every analytics
// query is already confined to an organization, and a portable value lets a
// URL filter survive an organization switch as "no rows" rather than as a
// different agent.
func Identity(t Type, label string) string {
	switch t {
	case "":
		return ""
	case TypeCustom:
		folded := strings.ToLower(norm.NFKC.String(strings.Join(strings.Fields(label), " ")))
		sum := sha256.Sum256([]byte(folded))
		return "custom:" + hex.EncodeToString(sum[:])[:customIdentityHexLen]
	default:
		return string(t)
	}
}

// ValidIdentity reports whether a wire value is a well-formed identity (a
// built-in type name or a custom digest). Used at every read boundary before
// a value is bound into a query.
func ValidIdentity(s string) bool {
	return identityShape.MatchString(s)
}

// TypeOfIdentity recovers the type from an identity; "" when malformed.
func TypeOfIdentity(id string) Type {
	if !ValidIdentity(id) {
		return ""
	}
	if strings.HasPrefix(id, "custom:") {
		return TypeCustom
	}
	return Type(id)
}
