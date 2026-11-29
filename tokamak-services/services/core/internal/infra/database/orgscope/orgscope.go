// Package orgscope builds the per-org GORM WHERE condition that org-owned
// repositories apply to every read.
//
// The ctx-marking primitives (OrgID/WithOrgID/WithoutOrgScope) are
// domain-owned — see core/internal/domain/orgscope — so that domain services
// can express "this lookup is platform-wide" without importing infra (plan
// §6.1). This package re-exports them under the same names so existing
// raw-gorm repositories and background dispatchers keep a single import path,
// and adds the GORM-specific query-building half (Condition/ApplyTo) that
// domain must not depend on.
package orgscope

import (
	"context"

	"gorm.io/gen/field"
	"gorm.io/gorm"

	domainorgscope "tokamak/core/internal/domain/orgscope"
)

// WithOrgID pins orgID as the active organization for org-scoped reads under
// ctx. See core/internal/domain/orgscope.WithOrgID for the full doc.
func WithOrgID(ctx context.Context, orgID int64) context.Context {
	return domainorgscope.WithOrgID(ctx, orgID)
}

// WithoutOrgScope marks ctx so OrgID/ApplyTo/Condition skip org filtering
// unconditionally. See core/internal/domain/orgscope.WithoutOrgScope for the
// full doc.
func WithoutOrgScope(ctx context.Context) context.Context {
	return domainorgscope.WithoutOrgScope(ctx)
}

// OrgID returns the caller's active organization id from ctx, or (0, false)
// when there is none. See core/internal/domain/orgscope.OrgID for the full
// doc.
func OrgID(ctx context.Context) (int64, bool) {
	return domainorgscope.OrgID(ctx)
}

// ApplyTo narrows a raw-gorm query to the caller's active organization,
// returning db unchanged for system/background callers that have no org in
// context. It is the *gorm.DB analogue of Condition (which targets gorm-gen
// typed queries) and replaces the three-line
//
//	if orgID, ok := orgscope.OrgID(ctx); ok {
//		q = q.Where("organization_id = ?", orgID)
//	}
//
// pattern repeated across the org-owned raw-gorm repositories, so the filter
// is applied one consistent way and can't be silently forgotten on a new read.
func ApplyTo(ctx context.Context, db *gorm.DB) *gorm.DB {
	if orgID, ok := OrgID(ctx); ok {
		return db.Where("organization_id = ?", orgID)
	}
	return db
}

// Condition builds an `<table>.organization_id = <activeOrg>` gorm-gen
// condition for the caller's active org. The bool is false when there is no
// org in context, in which case the caller skips the filter.
//
// table must be the physical table name (e.g. "providers"); it is used to
// qualify the column so the condition is unambiguous under joins.
func Condition(ctx context.Context, table string) (field.Expr, bool) {
	orgID, ok := OrgID(ctx)
	if !ok {
		return nil, false
	}
	return field.NewInt64(table, "organization_id").Eq(orgID), true
}
