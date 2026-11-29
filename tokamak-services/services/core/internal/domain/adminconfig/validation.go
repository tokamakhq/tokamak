package adminconfig

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/config"
)

const maxValueLength = 1024

func validateEffectiveOverride(cfg *config.Config, key, value string) error {
	if key != "STREAM_TIMEOUT" {
		return nil
	}
	if cfg == nil {
		return errors.New("stream lifetime configuration is unavailable")
	}
	candidate := *cfg
	applyToConfig(&candidate, key, value)
	return candidate.ValidateStreamLifetime()
}

// validateValue checks a candidate override against the registry entry's
// declared type, options and overlay validator. It never echoes the input,
// which might accidentally contain a secret, and it rejects non-editable and
// unknown keys outright.
func validateValue(key, value string) error {
	reg, ok := RegistryMap[key]
	if !ok || !reg.Editable {
		return errors.New("setting is not admin-configurable")
	}

	if len(value) > maxValueLength {
		return errors.New("setting value is too long")
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return errors.New("setting value contains forbidden control characters")
	}

	trimmed := strings.TrimSpace(value)
	// "Set to empty" is deliberately not expressible through an override:
	// clearing a setting is the reset path (source='env'). Refusing here
	// makes that contract explicit at the API instead of relying on the UI's
	// submit guard; a legacy empty row that reaches the store anyway is
	// reported in the apply loop's rejection list, never applied.
	if trimmed == "" {
		return errors.New("setting value must not be empty; reset the override to restore the environment value")
	}
	switch reg.ValueType {
	case "bool":
		if _, err := strconv.ParseBool(trimmed); err != nil {
			return errors.New("setting requires a boolean")
		}
	case "int":
		if _, err := strconv.ParseInt(trimmed, 10, 64); err != nil {
			return errors.New("setting requires an integer")
		}
	case "float":
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("setting requires a finite number")
		}
	case "duration":
		if _, err := time.ParseDuration(trimmed); err != nil {
			return errors.New("setting requires a Go duration (e.g. 30s, 5m, 2h)")
		}
	case "string":
		// length/control checks above suffice
	default:
		return errors.New("setting has an unsupported value type")
	}

	if len(reg.Options) > 0 {
		found := false
		for _, opt := range reg.Options {
			if trimmed == opt {
				found = true
				break
			}
		}
		if !found {
			return errors.New("setting value is not one of the allowed options")
		}
	}

	if reg.Validate != nil {
		// The hook sees the same canonical (trimmed) form every generic rule
		// above checked, so whitespace can never make the two disagree.
		return reg.Validate(trimmed)
	}
	return nil
}

// ValidateValue checks value for key as UpdateEntry would, without storing
// it: a typed surface that writes several keys in one save validates them
// all first, so a later key's refusal cannot leave the save half-applied.
func ValidateValue(key, value string) error {
	if reg, ok := RegistryMap[key]; !ok || !reg.Editable {
		return fmt.Errorf("config key %q is not in the admin-visible registry", key)
	}
	return validateValue(key, strings.TrimSpace(value))
}
