// Package passwordauth holds the rules for Tokamak's own email-and-password
// sign-in: what a valid email, password and display name are, the typed
// refusals the flow can produce, and the signed one-time links that carry
// email verification and password reset.
//
// The credential itself is never stored here. Keycloak remains the identity
// source: it holds the password hash, enforces the realm password policy and
// brute-force lockout, and issues the session tokens. This package only
// describes the Tokamak-side contract around it, so it imports no HTTP or
// database package (R1).
package passwordauth

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"unicode/utf8"
)

const (
	// MinPasswordLength is Tokamak's floor. The realm policy may be stricter;
	// its refusal is passed through as ErrWeakPassword.
	MinPasswordLength = 10
	// MaxPasswordLength bounds the work a hash costs and the request size.
	MaxPasswordLength = 128
	// MaxEmailLength follows RFC 5321's path limit.
	MaxEmailLength = 254
	// MaxNameLength bounds the display name stored on the identity.
	MaxNameLength = 120
)

// Typed refusals. Handlers map each to a stable wire code; callers compare
// with errors.Is.
var (
	ErrDisabled              = errors.New("password sign-in is not enabled")
	ErrSignupDisabled        = errors.New("self-service sign-up is not enabled")
	ErrMailUnavailable       = errors.New("account email delivery is not configured")
	ErrInvalidCredentials    = errors.New("invalid email or password")
	ErrEmailNotVerified      = errors.New("email address is not verified")
	ErrAccountSetupRequired  = errors.New("account needs a step only the hosted sign-in can complete")
	ErrSecondFactorRequired  = errors.New("account uses a second factor that emailed-code sign-in cannot satisfy")
	ErrProviderUnavailable   = errors.New("identity provider unavailable")
	ErrInvalidLink           = errors.New("link is invalid or has expired")
	ErrInvalidEmail          = errors.New("enter a valid email address")
	ErrInvalidName           = errors.New("name is too long or contains control characters")
	ErrUserExists            = errors.New("an account with this email already exists")
	ErrDirectoryUserNotFound = errors.New("directory user not found")
)

// WeakPasswordError reports a password the Tokamak floor or the realm policy
// refused. Message is safe to show the person typing it.
type WeakPasswordError struct{ Message string }

func (e *WeakPasswordError) Error() string { return e.Message }

// IsWeakPassword reports whether err is a password-policy refusal and returns
// its user-facing message.
func IsWeakPassword(err error) (string, bool) {
	var weak *WeakPasswordError
	if errors.As(err, &weak) {
		return weak.Message, true
	}
	return "", false
}

// NormalizeEmail trims and lower-cases an address and checks that it is a
// single bare address. Display-name forms ("Ann <a@b.c>") are refused so the
// stored value is exactly what the person typed.
func NormalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > MaxEmailLength || strings.ContainsAny(email, "\r\n\t ") {
		return "", ErrInvalidEmail
	}
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email || parsed.Name != "" {
		return "", ErrInvalidEmail
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", ErrInvalidEmail
	}
	return email, nil
}

// ValidatePassword applies Tokamak's floor. It never trims: leading and
// trailing spaces are part of the secret.
func ValidatePassword(password string) error {
	n := utf8.RuneCountInString(password)
	if n < MinPasswordLength {
		return &WeakPasswordError{Message: fmt.Sprintf("Use at least %d characters.", MinPasswordLength)}
	}
	if len(password) > MaxPasswordLength {
		return &WeakPasswordError{Message: fmt.Sprintf("Use at most %d characters.", MaxPasswordLength)}
	}
	if !utf8.ValidString(password) {
		return &WeakPasswordError{Message: "Password contains invalid characters."}
	}
	return nil
}

// NormalizeName trims a display name and refuses control characters, which
// would otherwise reach email headers and the profile.
func NormalizeName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if utf8.RuneCountInString(name) > MaxNameLength {
		return "", ErrInvalidName
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalidName
		}
	}
	return name, nil
}

// SplitName turns a display name into the first/last pair a directory stores.
// Everything after the first space is the last name.
func SplitName(name string) (first, last string) {
	name = strings.TrimSpace(name)
	first, last, _ = strings.Cut(name, " ")
	return strings.TrimSpace(first), strings.TrimSpace(last)
}

// TokenSet is the session a successful password sign-in returns. It has the
// same shape as the OIDC token response the redirect flow produces, so the
// clients store and refresh it the same way.
type TokenSet struct {
	AccessToken      string
	RefreshToken     string
	TokenType        string
	ExpiresIn        int
	RefreshExpiresIn int
	Scope            string
	// EmailVerified is read from the issued access token. It is a second
	// check behind the realm's own verify-email requirement.
	EmailVerified bool
}

// DirectoryUser is the identity-provider account behind an email address.
type DirectoryUser struct {
	ID            string
	Email         string
	EmailVerified bool
	Enabled       bool
	FirstName     string
	LastName      string
	// RequiredActions are the steps the directory still wants this account to
	// complete (an authenticator to configure, a password to update, ...).
	RequiredActions []string
}

// PendingActions lists the required actions other than confirming the email
// address, which a proven email code satisfies itself.
func (u DirectoryUser) PendingActions() []string {
	var out []string
	for _, a := range u.RequiredActions {
		if a != "VERIFY_EMAIL" {
			out = append(out, a)
		}
	}
	return out
}

// DisplayName joins the stored first and last names.
func (u DirectoryUser) DisplayName() string {
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

// NewUser is a self-service registration request after validation. An
// empty Password creates an account with no password (sign-in by emailed
// code, or later through an identity provider); EmailVerified is set only
// when the caller has already proven the address.
type NewUser struct {
	Email         string
	Password      string
	FirstName     string
	LastName      string
	EmailVerified bool
}
