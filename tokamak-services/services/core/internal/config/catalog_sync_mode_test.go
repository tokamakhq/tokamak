package config

import (
	"testing"
)

// The catalog admin freeze lifts the earlier boot refusal of
// inbox-mode sync: every value loads and is kept as given; the sync reads an
// empty or unknown value as legacy.
func TestCatalogSyncModeInboxLoads(t *testing.T) {
	for _, tc := range []struct {
		value, want string
	}{
		{value: "legacy", want: "legacy"},
		{value: "", want: "legacy"},
		{value: "bogus", want: "bogus"},
		{value: "inbox", want: "inbox"},
		{value: " Inbox ", want: " Inbox "},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("CATALOG_SYNC_MODE", tc.value)
			cfg, err := loadWithBilling(t, nil)
			if err != nil {
				t.Fatalf("Load() error = %v; want none", err)
			}
			if cfg.CatalogSyncMode != tc.want {
				t.Fatalf("CatalogSyncMode = %q; want %q", cfg.CatalogSyncMode, tc.want)
			}
		})
	}
}

// PRICE_SOURCE loads as given (default legacy); pricesource.ParseMode reads
// it at boot, an unknown value as legacy.
func TestPriceSourceLoads(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{value: "", want: "legacy"}, {value: "shadow", want: "shadow"}, {value: "offerings", want: "offerings"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if tc.value != "" {
				t.Setenv("PRICE_SOURCE", tc.value)
			}
			cfg, err := loadWithBilling(t, nil)
			if err != nil {
				t.Fatalf("Load() error = %v; want none", err)
			}
			if cfg.PriceSource != tc.want {
				t.Fatalf("PriceSource = %q; want %q", cfg.PriceSource, tc.want)
			}
		})
	}
}
