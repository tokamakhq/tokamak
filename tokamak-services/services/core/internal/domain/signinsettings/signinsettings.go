// Package signinsettings is core's view of the auth service's sign-in policy:
// which Tokamak-served methods are on, which the deployment can serve at all,
// and the console's overrides. Core does not own these switches (tokamak-auth
// does, next to its own data, and enforces them on every request); this
// package is the port the platform console's typed endpoint uses to read and
// change them, so the handler depends on no infrastructure package.
package signinsettings

import (
	"context"
	"fmt"
)

// Switches is one value per Tokamak-served switch.
type Switches struct {
	Password   bool `json:"password"`
	EmailCode  bool `json:"email_code"`
	SelfSignup bool `json:"self_signup"`
}

// Get reads a switch by its name: password, email_code or self_signup.
func (s Switches) Get(key string) bool {
	switch key {
	case "password":
		return s.Password
	case "email_code":
		return s.EmailCode
	case "self_signup":
		return s.SelfSignup
	}
	return false
}

// State is the auth service's live sign-in policy.
type State struct {
	// Effective is what is on right now.
	Effective Switches `json:"effective"`
	// Capable is what the deployment can serve at all (Keycloak, mail and
	// signing secrets configured). A switch that is not capable cannot be
	// turned on.
	Capable Switches `json:"capable"`
	// Defaults are the deployment's own env switches.
	Defaults Switches `json:"defaults"`
	// Overrides are the console's choices; a missing key means "use the
	// default".
	Overrides map[string]bool `json:"overrides"`
	// NotConfigured says, for each switch that is not capable, what is
	// missing.
	NotConfigured map[string]string `json:"not_configured"`
}

// Error is a refusal the auth service answered with, carrying its stable code
// so the console can show it.
type Error struct {
	Status  int
	Code    string
	Message string
	Reason  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("auth sign-in settings: %d %s: %s", e.Status, e.Code, e.Message)
}

// Client reads and writes the auth service's sign-in overrides.
type Client interface {
	Get(ctx context.Context) (State, error)
	// Put stores overrides for the named switches and returns the new state.
	Put(ctx context.Context, settings map[string]bool, updatedBy string) (State, error)
	// Reset removes the overrides for the named switches, or every override
	// when none are named, so those switches return to their env default.
	Reset(ctx context.Context, keys ...string) (State, error)
}
