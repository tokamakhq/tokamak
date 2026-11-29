// Package configenv resolves service-owned runtime names before application boot.
// The generated catalog is checked against service readers in CI. Values never
// appear in diagnostics, including parse errors and conflicting migration aliases.
package configenv

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"tokamak/contract/browserauth"
)

//go:embed catalog.json
var catalogJSON []byte

type Condition struct {
	Key    string `json:"key"`
	Equals string `json:"equals"`
}

type Entry struct {
	Service      string      `json:"service"`
	Key          string      `json:"key"`
	Runtime      string      `json:"runtime"`
	Type         string      `json:"type"`
	Default      *string     `json:"default"`
	Sensitive    bool        `json:"sensitive"`
	Required     bool        `json:"required"`
	RequiredWhen []Condition `json:"required_when"`
}

type Catalog struct {
	Entries   []Entry             `json:"entries"`
	Forbidden map[string][]string `json:"forbidden"`
}

func ReadCatalog() Catalog {
	var c Catalog
	if err := json.Unmarshal(catalogJSON, &c); err != nil {
		panic("invalid embedded configuration catalog")
	}
	return c
}

func environment(input map[string]string) (string, error) {
	a, b := input["TOKAMAK_ENVIRONMENT"], input["ENVIRONMENT"]
	normalize := func(s string) string {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "dev", "development", "local", "test":
			return "dev"
		case "stag", "staging":
			return "stag"
		case "prod", "production":
			return "prod"
		default:
			return ""
		}
	}
	if a != "" && b != "" && normalize(a) != normalize(b) {
		return "", errors.New("TOKAMAK_ENVIRONMENT conflicts with ENVIRONMENT")
	}
	if a == "" {
		a = b
	}
	e := normalize(a)
	if e == "" {
		return "", errors.New("TOKAMAK_ENVIRONMENT must be dev, stag or prod")
	}
	return e, nil
}

// Resolve is pure: a failed validation cannot partially alter the process.
// Legacy reader names are supported for one coordinated deployment migration.
func Resolve(service string, input map[string]string) (map[string]string, []string, error) {
	switch service {
	case "core", "gateway", "auth", "billing":
	default:
		return nil, nil, errors.New("unknown configuration service")
	}
	env, err := environment(input)
	if err != nil {
		return nil, nil, err
	}
	c := ReadCatalog()
	out := map[string]string{}
	known := map[string]bool{}
	var warnings []string
	label := func(e Entry) string { return strings.ToUpper(env) + "_" + strings.TrimPrefix(e.Runtime, "TOKAMAK_") }
	for _, key := range c.Forbidden[service] {
		if input[key] != "" {
			return nil, nil, fmt.Errorf("%s_%s: forbidden input %s", strings.ToUpper(env), strings.ToUpper(service), key)
		}
	}
	for _, e := range c.Entries {
		if e.Service != service {
			continue
		}
		known[e.Key], known[e.Runtime] = true, true
		v, has := input[e.Runtime]
		old, hasOld := input[e.Key]
		if e.Runtime == "TOKAMAK_ENVIRONMENT" {
			v, has = env, true
			hasOld = false
		}
		if has && hasOld && e.Runtime != e.Key && v != old {
			return nil, nil, fmt.Errorf("%s: conflicting aliases %s and %s", label(e), e.Runtime, e.Key)
		}
		if !has && hasOld {
			v, has = old, true
			if e.Runtime != e.Key {
				warnings = append(warnings, label(e)+": legacy alias "+e.Key)
			}
		}
		if !has {
			continue
		}
		if v != "" {
			valid := true
			switch e.Type {
			case "bool":
				_, err = strconv.ParseBool(v)
				valid = err == nil
			case "int":
				_, err = strconv.ParseInt(v, 10, 64)
				valid = err == nil
			case "float":
				var number float64
				number, err = strconv.ParseFloat(v, 64)
				valid = err == nil && !math.IsNaN(number) && !math.IsInf(number, 0)
			case "duration":
				_, err = time.ParseDuration(v)
				valid = err == nil
			}
			if !valid {
				return nil, nil, fmt.Errorf("%s: invalid %s", label(e), e.Type)
			}
		}
		if e.Key == "TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION" && v != "" {
			// The shared middleware historically recognizes exactly "1".
			enabled, _ := strconv.ParseBool(v)
			v = "0"
			if enabled {
				v = "1"
			}
		}
		out[e.Key] = v
	}
	// Reject canonical settings owned by another service, including typos. OS,
	// runtime and dependency variables are untouched. A recognized old reader
	// name wins over the prefix heuristic during the compatibility window.
	for key := range input {
		if known[key] || key == "TOKAMAK_ENVIRONMENT" {
			continue
		}
		for _, entry := range c.Entries {
			if entry.Key == key && entry.Sensitive && input[key] != "" {
				return nil, nil, fmt.Errorf("%s_%s: misplaced credential %s", strings.ToUpper(env), strings.ToUpper(service), key)
			}
		}
		for _, owner := range []string{"CORE", "AUTH", "GATEWAY", "BILLING"} {
			if strings.HasPrefix(key, "TOKAMAK_"+owner+"_") {
				if owner == strings.ToUpper(service) {
					for _, entry := range c.Entries {
						if entry.Service == service && oneEditApart(key, entry.Runtime) {
							return nil, nil, fmt.Errorf("%s: unrecognized setting resembles %s", key, entry.Runtime)
						}
					}
					warnings = append(warnings, key+": not used by this image")
					break
				}
				return nil, nil, fmt.Errorf("%s_%s: unknown or misplaced setting %s", strings.ToUpper(env), strings.ToUpper(service), key)
			}
		}
		if strings.HasPrefix(key, "DEV_") || strings.HasPrefix(key, "STAG_") || strings.HasPrefix(key, "PROD_") {
			return nil, nil, errors.New("environment prefixes are diagnostic labels, not runtime variable names")
		}
	}
	// Check required fields against application defaults without exporting those
	// defaults into the environment (SDKs and legacy loaders keep their semantics).
	effective := func(key string) string {
		if v := out[key]; v != "" {
			return v
		}
		for _, e := range c.Entries {
			if e.Service == service && e.Key == key && e.Default != nil {
				return *e.Default
			}
		}
		return ""
	}
	for _, e := range c.Entries {
		if e.Service != service {
			continue
		}
		required := e.Required
		for _, condition := range e.RequiredWhen {
			v := effective(condition.Key)
			if condition.Equals == "true" {
				b, _ := strconv.ParseBool(v)
				required = required || b
			} else {
				required = required || v == condition.Equals
			}
		}
		// Retain service DSN fallback while migrating existing deployments.
		v := effective(e.Key)
		if v == "" && (e.Key == "TOKAMAK_AUTH_DB_DSN" || e.Key == "TOKAMAK_BILLING_DB_DSN") {
			v = out["DB_POSTGRESQL_WRITE_DSN"]
		}
		if required && v == "" {
			return nil, nil, fmt.Errorf("%s: required setting is missing", label(e))
		}
	}
	if service == "auth" {
		secure, err := strconv.ParseBool(effective("TOKAMAK_AUTH_REFRESH_COOKIE_SECURE"))
		if err != nil {
			return nil, nil, errors.New("TOKAMAK_AUTH_REFRESH_COOKIE_SECURE: invalid bool")
		}
		if _, err := browserauth.NewPolicy(secure, browserauth.Origins(effective("TOKAMAK_AUTH_BROWSER_ORIGINS"))); err != nil {
			return nil, nil, err
		}
		if env == "prod" && !secure {
			return nil, nil, errors.New("PROD_AUTH_REFRESH_COOKIE_SECURE: insecure cookies are forbidden")
		}
	}
	if env == "prod" {
		if err := validateProduction(service, out); err != nil {
			return nil, nil, err
		}
	}
	sort.Strings(warnings)
	return out, warnings, nil
}

// Configure runs once in the binary entrypoint, before goroutines or config
// loaders. Only explicitly supplied aliases are projected into legacy readers.
func Configure(service string) error {
	input := map[string]string{}
	for _, pair := range os.Environ() {
		k, v, _ := strings.Cut(pair, "=")
		input[k] = v
	}
	prepared, profile, err := Prepare(service, input)
	if err != nil {
		return err
	}
	resolved, warnings, err := Resolve(service, prepared)
	if err != nil {
		return err
	}
	for k, v := range resolved {
		if err := os.Setenv(k, v); err != nil {
			return errors.New("could not initialize service configuration")
		}
	}
	for _, warning := range warnings {
		fmt.Fprintln(os.Stderr, warning)
	}
	setStartupReport(BuildReport(service, input, prepared, resolved, profile))
	return nil
}
