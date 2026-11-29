package adminconfig

import (
	"reflect"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/config"
)

var durationType = reflect.TypeOf(time.Duration(0))

// applyToConfig overrides the config.Config field whose `env` struct tag matches
// key with value, parsed into the field's kind. Only keys present in the
// Registry are applied; keys with no matching env-tagged field (e.g. dynamic
// config-service keys such as AGENT_POOL_* / PM_SLACK_*) are ignored.
//
// Resolving the field from the existing `env` tag — rather than a hand-
// maintained key->setter map — means a newly registered key applies
// automatically. There is no separate setter to forget, which previously
// caused admin overrides to be silently dropped for any Registry key that
// lacked one (the SLACK_* setter gap this package used to have).
//
// Malformed numeric / bool / duration values are left at the existing
// (env-derived) value rather than being zeroed.
func applyToConfig(cfg *config.Config, key, value string) {
	if reg, registered := RegistryMap[key]; !registered || !reg.Editable {
		return
	}
	// LOGIN_METHODS is applied through the same parser boot uses. A plain
	// comma split would keep " Microsoft ", repeats and capitals that the
	// validator accepted, so the live list would differ from what the same
	// value produces at boot, and clients matching exact names would drop
	// the entries.
	if key == "LOGIN_METHODS" {
		if methods, err := config.ParseLoginMethods(value); err == nil {
			cfg.LoginMethods = methods
		}
		return
	}
	field, ok := envField(cfg, key)
	if !ok || !field.CanSet() {
		return
	}
	setField(field, value)
}

// envField returns the addressable config.Config field whose `env` tag name
// (ignoring options like ",notEmpty") equals key.
//
// It scans only top-level fields; env-tagged fields nested inside sub-structs
// (e.g. AutomationConfig) are not resolved. No Registry key maps to a nested
// field today, and TestEveryRegistryKeyIsApplicable fails if one ever does —
// add recursion here if a nested key needs to become admin-configurable.
func envField(cfg *config.Config, key string) (reflect.Value, bool) {
	v := reflect.ValueOf(cfg).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("env")
		if tag == "" {
			continue
		}
		name := tag
		if comma := strings.IndexByte(tag, ','); comma >= 0 {
			name = tag[:comma]
		}
		if name == key {
			return v.Field(i), true
		}
	}
	return reflect.Value{}, false
}

// setField parses value into field's kind. Parse failures are no-ops so a bad
// override never clobbers a good value with a zero.
func setField(field reflect.Value, value string) {
	switch field.Kind() {
	case reflect.String:
		// Same discipline as the numeric/bool branches: validation checks the
		// trimmed form (including Options membership), so apply the trimmed
		// form too — otherwise a stored value with stray whitespace would
		// pass validation yet land untrimmed in the live config.
		field.SetString(strings.TrimSpace(value))
	case reflect.Bool:
		if b, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			field.SetBool(b)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if field.Type() == durationType {
			if d, err := time.ParseDuration(strings.TrimSpace(value)); err == nil {
				field.SetInt(int64(d))
			}
			return
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			field.SetInt(n)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
			field.SetUint(n)
		}
	case reflect.Float32:
		// bitSize must match the field width: parsing a float32 field at
		// bitSize 64 would let an out-of-float32-range value silently become
		// ±Inf. ParseFloat(..., 32) returns ErrRange for those, so they are
		// left unchanged like any other bad parse.
		if f, err := strconv.ParseFloat(strings.TrimSpace(value), 32); err == nil {
			field.SetFloat(f)
		}
	case reflect.Float64:
		if f, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			field.SetFloat(f)
		}
	case reflect.Slice:
		if field.Type().Elem().Kind() == reflect.String {
			// An empty/whitespace value yields an empty slice — an explicit
			// "clear the list", not a no-op (unlike the numeric/bool cases).
			field.Set(reflect.ValueOf(splitCSV(value)))
		}
	default:
		// values not listed above need no handling here
	}
}

func splitCSV(value string) []string {
	raw := strings.Split(value, ",")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
