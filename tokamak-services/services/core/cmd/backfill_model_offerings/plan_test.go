package main

import (
	"strings"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
)

// A routing name can hold 128 characters, a model's public id 64; the
// planner links unlinked rows to a catalog only when the key fits.
func TestFitsCatalogPublicID(t *testing.T) {
	for _, tc := range []struct {
		key  string
		fits bool
	}{
		{"acme/m", true},
		{strings.Repeat("a", 64), true},
		{strings.Repeat("a", 65), false},
		{strings.Repeat("a", 128), false},
		// varchar counts characters: 64 two-byte runes fit.
		{strings.Repeat("é", 64), true},
		{strings.Repeat("é", 65), false},
	} {
		if got := fitsCatalogPublicID(tc.key); got != tc.fits {
			t.Errorf("fitsCatalogPublicID(%d characters, %d bytes) = %v; want %v", len([]rune(tc.key)), len(tc.key), got, tc.fits)
		}
	}
}

// costSource: a manual cost only for an administrator's pre-#666 manual
// price, never for the manual mark the sell mirror leaves with a legacy
// cost on a row the backfill has not reached.
func TestCostSource(t *testing.T) {
	p := openCost{}
	manualRow := row{pricingSource: "manual"}
	for _, tc := range []struct {
		name string
		r    row
		open map[domainmodel.CostSource]openCost
		want domainmodel.CostSource
	}{
		{"synced price", row{pricingSource: "synced"}, nil, domainmodel.CostSourceLegacy},
		{"pre-#666 manual price", manualRow, nil, domainmodel.CostSourceManual},
		{"manual mark of the sell mirror", manualRow, map[domainmodel.CostSource]openCost{domainmodel.CostSourceLegacy: p}, domainmodel.CostSourceLegacy},
		{"manual price with a synced cost", manualRow, map[domainmodel.CostSource]openCost{domainmodel.CostSourceSynced: p}, domainmodel.CostSourceManual},
		{"backfilled: the mark is the backfill's", row{pricingSource: "manual", backfilled: true}, nil, domainmodel.CostSourceLegacy},
		{"open manual cost", row{pricingSource: "manual", backfilled: true}, map[domainmodel.CostSource]openCost{domainmodel.CostSourceManual: p, domainmodel.CostSourceLegacy: p}, domainmodel.CostSourceManual},
	} {
		if got := costSource(tc.r, tc.open); got != tc.want {
			t.Errorf("%s: costSource = %s; want %s", tc.name, got, tc.want)
		}
	}
}
