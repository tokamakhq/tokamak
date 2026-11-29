package auth

import (
	"encoding/json"
	"time"
)

// PrincipalClaims represent the subset of JWT claims we care about.
type PrincipalClaims struct {
	Subject           string
	Issuer            string
	Audience          []string
	PreferredUsername string
	Email             string
	Name              string
	Picture           string
	Roles             []string
	FeatureFlags      []string
	Scopes            []string
	Attributes        map[string]any
	ExpiresAt         time.Time
	IssuedAt          time.Time
	NotBefore         time.Time
	TokenID           string
	AuthorizedParty   string
}

func extractStringSlice(value any) []string {
	if value == nil {
		return nil
	}

	switch raw := value.(type) {
	case []any:
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return raw
	}
	return nil
}

func claimString(value any) string {
	if str, ok := value.(string); ok {
		return str
	}
	return ""
}

func tokamakAttributesFromClaims(claims map[string]any) map[string]any {
	attrs := map[string]any{}
	if rawAttrs, ok := claims["attributes"].(map[string]any); ok {
		for k, v := range rawAttrs {
			attrs[k] = v
		}
	}
	for _, key := range []string{
		"tokamak.principal.type",
		"tokamak.principal.organization_id",
		"tokamak.rbac_version",
		"tokamak.token.lightweight",
		"organization_id",
		"active_organization_id",
	} {
		if value, ok := claims[key]; ok {
			attrs[key] = value
		}
	}
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}

func jwtNumericTime(value any) time.Time {
	switch timeValue := value.(type) {
	case float64:
		return time.Unix(int64(timeValue), 0).UTC()
	case int64:
		return time.Unix(timeValue, 0).UTC()
	case json.Number:
		if unixTime, err := timeValue.Int64(); err == nil {
			return time.Unix(unixTime, 0).UTC()
		}
	}
	return time.Time{}
}
