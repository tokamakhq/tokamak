// Package auth — adapter from infrastructure CompositeValidator onto
// the contract.TokenValidator interface that core/* depends on.
//
// Plan §5.7: core never imports internal/infrastructure/auth directly.
// Routes inside internal/core that need to validate a JWT depend on
// the contract.TokenValidator interface; this adapter is wired by
// Wire DI so the concrete CompositeValidator can satisfy that
// interface without leaking PrincipalClaims into core.
package auth

import (
	"context"

	"tokamak/contract"
)

// compositeTokenValidator adapts *CompositeValidator to
// contract.TokenValidator by projecting the rich PrincipalClaims
// down to the minimal TokenClaims surface.
type compositeTokenValidator struct {
	v *CompositeValidator
}

// NewTokenValidatorAdapter wraps a CompositeValidator so callers that
// only need contract.TokenValidator can consume it without depending
// on the infrastructure type. Returns nil when v is nil so wire DI
// keeps producing a usable *CompositeValidator field even when the
// adapter target is missing.
func NewTokenValidatorAdapter(v *CompositeValidator) contract.TokenValidator {
	if v == nil {
		return nil
	}
	return &compositeTokenValidator{v: v}
}

// Validate parses the JWT, picks the right concrete validator, and
// projects the resulting PrincipalClaims onto contract.TokenClaims.
func (a *compositeTokenValidator) Validate(ctx context.Context, rawToken string) (contract.TokenClaims, error) {
	claims, err := a.v.Validate(ctx, rawToken)
	if err != nil {
		return contract.TokenClaims{}, err
	}
	if claims == nil {
		return contract.TokenClaims{}, nil
	}
	return contract.TokenClaims{
		Subject: claims.Subject,
		Issuer:  claims.Issuer,
	}, nil
}
