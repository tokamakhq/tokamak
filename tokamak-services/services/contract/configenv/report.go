package configenv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type ReportRow struct {
	Name         string      `json:"name"`
	Sensitive    bool        `json:"sensitive"`
	State        string      `json:"state"`
	Source       string      `json:"source"`
	Value        *string     `json:"value,omitempty"`
	Comparison   string      `json:"comparison,omitempty"`
	Fingerprints []string    `json:"fingerprints,omitempty"`
	Requirements []Condition `json:"requirements,omitempty"`
	Item         string      `json:"item,omitempty"`
}

type Report struct {
	Service        string      `json:"service"`
	Environment    string      `json:"environment"`
	Profile        string      `json:"profile"`
	ImageVersion   string      `json:"image_version"`
	Pod            string      `json:"pod"`
	StartedAt      time.Time   `json:"started_at"`
	CatalogVersion string      `json:"catalog_version"`
	Digest         string      `json:"digest"`
	Rows           []ReportRow `json:"rows"`
}

var fingerprintKeys = map[string]bool{
	"TOKAMAK_CORE_BILLING_SERVICE_TOKEN":                     true,
	"TOKAMAK_CORE_BILLING_OPS_TOKEN":                         true,
	"TOKAMAK_BILLING_INTERNAL_TOKENS":                        true,
	"TOKAMAK_BILLING_OPS_TOKENS":                             true,
	"TOKAMAK_CORE_MODEL_PROVIDER_SECRET":                     true,
	"TOKAMAK_CORE_MODEL_PROVIDER_SECRET_PREVIOUS":            true,
	"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY":          true,
	"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_PREVIOUS": true,
	"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY":           true,
	"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_NEXT_PRIVATE_KEY":      true,
}

var reportState struct {
	sync.RWMutex
	report *Report
}

func BuildReport(service string, input, prepared, resolved map[string]string, profile string) Report {
	band, _ := environment(input)
	pod, _ := os.Hostname()
	catalogDigest := sha256.Sum256(catalogJSON)
	report := Report{
		Service: service, Environment: band, Profile: profile,
		ImageVersion: os.Getenv("TOKAMAK_IMAGE_VERSION"), Pod: pod,
		StartedAt: time.Now().UTC(), CatalogVersion: hex.EncodeToString(catalogDigest[:8]),
		Rows: []ReportRow{},
	}
	values, _ := ReadProfile(service, profile)
	known := map[string]bool{SettingsProfile: true, "TOKAMAK_IMAGE_VERSION": true}
	for _, entry := range ReadCatalog().Entries {
		if entry.Service != service {
			continue
		}
		known[entry.Key], known[entry.Runtime] = true, true
		row := ReportRow{Name: entry.Runtime, Sensitive: entry.Sensitive, Source: "default", State: "optional-unset", Requirements: entry.RequiredWhen}
		value, supplied := prepared[entry.Runtime]
		if !supplied {
			value, supplied = prepared[entry.Key]
		}
		_, runtimeSet := input[entry.Runtime]
		_, aliasSet := input[entry.Key]
		if runtimeSet || aliasSet {
			row.Source = "deployment"
			if !runtimeSet && entry.Key != entry.Runtime {
				row.State = "old-name"
			}
		} else if supplied {
			row.Source = "repository"
		}
		if supplied && row.State != "old-name" {
			row.State = "set"
		}
		if !supplied && entry.Default != nil && !entry.Sensitive {
			value = *entry.Default
			row.State = "default"
		}
		if entry.Runtime == "TOKAMAK_ENVIRONMENT" {
			value = band
			row.State = "set"
		}
		if value == "" && entry.Required {
			row.State = "missing"
		}
		if entry.Sensitive {
			if value == "" && !entry.Required {
				row.State = "optional-unset"
			}
			row.Item = "tokamak-runtime-" + service
			if fingerprintKeys[entry.Runtime] && value != "" {
				row.Fingerprints = fingerprints(value)
			}
		} else if supplied || entry.Default != nil || entry.Runtime == "TOKAMAK_ENVIRONMENT" {
			display := displayValue(value)
			row.Value = &display
		}
		if repository, exists := values[entry.Runtime]; exists && row.Source == "deployment" {
			row.Comparison = "overrides-repository"
			if value == repository {
				row.Comparison = "same-as-repository"
			}
		}
		report.Rows = append(report.Rows, row)
	}
	for key := range input {
		if !known[key] && strings.HasPrefix(key, "TOKAMAK_") && validReportName.MatchString(key) {
			report.Rows = append(report.Rows, ReportRow{Name: key, State: "not-used", Source: "deployment"})
		}
	}
	sort.Slice(report.Rows, func(first, second int) bool { return report.Rows[first].Name < report.Rows[second].Name })
	report.updateDigest()
	return report
}

func fingerprints(value string) []string {
	var result []string
	for _, token := range strings.Split(value, ",") {
		token = strings.TrimSpace(token)
		if len(token) < 32 {
			continue
		}
		digest := sha256.Sum256([]byte("tokamak-fingerprint-v1:" + token))
		result = append(result, hex.EncodeToString(digest[:16]))
	}
	sort.Strings(result)
	return result
}

func displayValue(value string) string {
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "[redacted URL]"
		}
		if parsed.User != nil {
			parsed.User = url.User("[redacted]")
		}
		if parsed.RawQuery != "" {
			parsed.RawQuery = "redacted"
		}
		parsed.Fragment = ""
		return parsed.String()
	}
	if len(value) > 4096 {
		return "[value too long]"
	}
	return value
}

func (report *Report) updateDigest() {
	raw, _ := json.Marshal(report.Rows)
	digest := sha256.Sum256(raw)
	report.Digest = hex.EncodeToString(digest[:])
}

func setStartupReport(report Report) {
	reportState.Lock()
	defer reportState.Unlock()
	reportState.report = &report
}

func CurrentReport() *Report {
	reportState.RLock()
	defer reportState.RUnlock()
	if reportState.report == nil {
		return nil
	}
	raw, _ := json.Marshal(reportState.report)
	var report Report
	_ = json.Unmarshal(raw, &report)
	return &report
}

func (report *Report) WithOverrides(values map[string]string) {
	for index := range report.Rows {
		row := &report.Rows[index]
		if value, exists := values[row.Name]; exists && !row.Sensitive && row.State != "not-used" {
			display := displayValue(value)
			row.Value = &display
			row.Source = "console"
		}
	}
	report.updateDigest()
}

var validReportName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var validFingerprint = regexp.MustCompile(`^[0-9a-f]{32}$`)
var validPod = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)

func ValidateReport(report *Report, service, band string) error {
	if report == nil || report.Service != service || report.Environment != band || !validPod.MatchString(report.Pod) ||
		len(report.Rows) > 1024 || len(report.ImageVersion) > 128 || len(report.CatalogVersion) > 64 ||
		(report.Profile != "" && report.Profile != band) {
		return errors.New("invalid environment report identity")
	}
	entries := map[string]Entry{}
	for _, entry := range ReadCatalog().Entries {
		if entry.Service == service {
			entries[entry.Runtime] = entry
		}
	}
	seen := map[string]bool{}
	for index := range report.Rows {
		row := &report.Rows[index]
		if !validReportName.MatchString(row.Name) || seen[row.Name] {
			return errors.New("invalid environment report key")
		}
		seen[row.Name] = true
		entry, known := entries[row.Name]
		if !known {
			*row = ReportRow{Name: row.Name, State: "not-used", Source: "deployment"}
			continue
		}
		row.Sensitive = entry.Sensitive
		row.Requirements = entry.RequiredWhen
		row.Item = ""
		if entry.Sensitive {
			row.Value = nil
			row.Item = "tokamak-runtime-" + service
		} else if row.Value != nil {
			value := displayValue(*row.Value)
			row.Value = &value
		}
		if !fingerprintKeys[row.Name] {
			row.Fingerprints = nil
		}
		if len(row.Fingerprints) > 16 {
			return errors.New("too many secret fingerprints")
		}
		for _, fingerprint := range row.Fingerprints {
			if !validFingerprint.MatchString(fingerprint) {
				return errors.New("invalid secret fingerprint")
			}
		}
		if !oneOf(row.Source, "default", "deployment", "repository", "console") ||
			!oneOf(row.State, "set", "default", "optional-unset", "old-name", "missing", "not-used") ||
			!oneOf(row.Comparison, "", "same-as-repository", "overrides-repository") {
			return errors.New("invalid environment report state")
		}
	}
	report.updateDigest()
	return nil
}

func oneOf(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}
