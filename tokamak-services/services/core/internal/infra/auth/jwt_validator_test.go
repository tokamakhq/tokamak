package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/core/internal/domain/user"
)

func TestJWTValidatorResourceTokenPurpose(t *testing.T) {
	signingKey := []byte(strings.Repeat("fixture-", 8))
	validator, err := NewJWTValidator(signingKey, "tokamak", 0)
	if err != nil {
		t.Fatal(err)
	}
	composite := NewCompositeValidator(nil, validator, nil)
	for _, test := range []struct {
		name           string
		purpose        any
		nullPurpose    bool
		lightweight    any
		expiry         any
		method         jwt.SigningMethod
		issuer         string
		signingKey     []byte
		missingSubject bool
		valid          bool
	}{
		{name: "access", purpose: "access", valid: true},
		{name: "legacy access", lightweight: true, valid: true},
		{name: "untyped"},
		{name: "refresh", purpose: "refresh"},
		{name: "refresh with marker", purpose: "refresh", lightweight: true},
		{name: "reset with marker", purpose: "password-reset", lightweight: true},
		{name: "empty purpose", purpose: "", lightweight: true},
		{name: "non-string purpose", purpose: true, lightweight: true},
		{name: "null purpose", nullPurpose: true, lightweight: true},
		{name: "object purpose", purpose: map[string]any{"type": "access"}, lightweight: true},
		{name: "array purpose", purpose: []string{"access"}, lightweight: true},
		{name: "string marker", lightweight: "true"},
		{name: "false marker", lightweight: false},
		{name: "missing expiry", purpose: "access", expiry: "missing"},
		{name: "malformed expiry", purpose: "access", expiry: "invalid"},
		{name: "expired", purpose: "access", expiry: time.Now().Add(-time.Hour).Unix()},
		{name: "wrong algorithm", purpose: "access", method: jwt.SigningMethodHS384},
		{name: "wrong issuer", purpose: "access", issuer: "other-issuer"},
		{name: "wrong signature", purpose: "access", signingKey: []byte(strings.Repeat("other-fixture-", 4))},
		{name: "missing subject", purpose: "access", missingSubject: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := jwt.MapClaims{"sub": "42", "iss": "tokamak", "exp": time.Now().Add(time.Hour).Unix()}
			if test.purpose != nil || test.nullPurpose {
				claims["type"] = test.purpose
			}
			if test.issuer != "" {
				claims["iss"] = test.issuer
			}
			if test.missingSubject {
				delete(claims, "sub")
			}
			if test.lightweight != nil {
				claims["tokamak.token.lightweight"] = test.lightweight
			}
			if test.expiry == "missing" {
				delete(claims, "exp")
			} else if test.expiry != nil {
				claims["exp"] = test.expiry
			}
			method := test.method
			if method == nil {
				method = jwt.SigningMethodHS256
			}
			key := signingKey
			if test.signingKey != nil {
				key = test.signingKey
			}
			raw, err := jwt.NewWithClaims(method, claims).SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			for name, validate := range map[string]func(context.Context, string) (*PrincipalClaims, error){
				"direct": validator.Validate, "composite": composite.Validate,
			} {
				principal, err := validate(context.Background(), raw)
				if (err == nil) != test.valid || (test.valid && (principal == nil || principal.Subject != "42")) {
					t.Errorf("%s: principal=%+v err=%v, want valid=%t", name, principal, err, test.valid)
				}
			}
		})
	}
}

func TestJWTValidatorRejectsIssuedRefreshToken(t *testing.T) {
	signingKey := []byte(strings.Repeat("fixture-", 8))
	issuer, err := NewTokenIssuer(signingKey, "tokamak", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	validator, err := NewJWTValidator(signingKey, "tokamak", 0)
	if err != nil {
		t.Fatal(err)
	}
	composite := NewCompositeValidator(nil, validator, nil)
	account := &user.User{ID: 42}
	pair, err := issuer.IssueTokenPair(account, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := composite.Validate(context.Background(), pair.AccessToken); err != nil {
		t.Fatalf("issued access token rejected: %v", err)
	}
	if _, err := composite.Validate(context.Background(), pair.RefreshToken); err == nil {
		t.Fatal("issued refresh token accepted as a resource bearer")
	}
	impersonation, err := issuer.IssueImpersonationAccessToken(account, nil, "7", "operator@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := composite.Validate(context.Background(), impersonation); err != nil {
		t.Fatalf("issued impersonation access token rejected: %v", err)
	}
	for name, raw := range map[string]string{"access": pair.AccessToken, "impersonation": impersonation} {
		t.Run(name+" purpose", func(t *testing.T) {
			token, err := jwt.Parse(raw, func(*jwt.Token) (any, error) { return signingKey, nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
			if err != nil {
				t.Fatal(err)
			}
			claims := token.Claims.(jwt.MapClaims)
			if claims["type"] != "access" || claims["tokamak.token.lightweight"] != true {
				t.Fatalf("issued token must have access purpose and legacy compatibility marker: type=%v, lightweight=%v", claims["type"], claims["tokamak.token.lightweight"])
			}
		})
	}
}
