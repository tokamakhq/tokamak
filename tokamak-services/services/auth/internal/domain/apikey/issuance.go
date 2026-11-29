package apikey

import (
	"errors"
	"regexp"
	"strings"
)

var (
	ErrKeyLimit           = errors.New("active API key limit reached; revoke an unused key before creating another")
	ErrIssuanceRate       = errors.New("API keys are being created too frequently; retry after one minute")
	ErrInstallationExists = errors.New("this CLI installation already has a key; reuse it or explicitly replace that key")
)

// IssuanceLimits are applied under the owner lock, across every auth replica.
// They are creation policy, never extra inference capacity.
type IssuanceLimits struct{ CLI, Manual, PerMinute int }

func (l IssuanceLimits) Defaults() IssuanceLimits {
	if l.CLI <= 0 {
		l.CLI = 20
	}
	if l.Manual <= 0 {
		l.Manual = 50
	}
	if l.PerMinute <= 0 {
		l.PerMinute = 30
	}
	return l
}

var installationPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func ValidInstallationID(s string) bool { return installationPattern.MatchString(s) }
func ValidateInstallation(source, id, name, replace string) error {
	if id == "" && name == "" && replace == "" {
		return nil
	}
	if source != SourceCLI || (id != "" && !ValidInstallationID(id)) || (id == "" && replace != "") || len(name) > 128 || strings.ContainsAny(name, "\r\n\x00") {
		return ErrInvalidRequest
	}
	if replace != "" && !ValidInstallationID(replace) {
		return ErrInvalidRequest
	}
	return nil
}
