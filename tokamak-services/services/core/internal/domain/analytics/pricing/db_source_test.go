package pricing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
)

type stubLookup struct {
	rows  map[string][]*domainmodel.ProviderModel
	calls int
}

func (s *stubLookup) FindByModelKey(_ context.Context, modelPublicID string) ([]*domainmodel.ProviderModel, error) {
	s.calls++
	return s.rows[modelPublicID], nil
}

func activeRow(modelID string, lines ...domainmodel.PriceLine) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{
		ModelPublicID: modelID,
		Active:        true,
		Pricing:       domainmodel.Pricing{Lines: lines},
	}
}

func line(unit domainmodel.PriceUnit, microUSDPer1K int64) domainmodel.PriceLine {
	return domainmodel.PriceLine{
		Unit:     unit,
		Amount:   domainmodel.MicroUSD(microUSDPer1K),
		Currency: "USD",
	}
}

func TestDBSource_LookupRoundTrip(t *testing.T) {
	stub := &stubLookup{
		rows: map[string][]*domainmodel.ProviderModel{
			"claude-opus-4-6": {activeRow("claude-opus-4-6",
				line(domainmodel.Per1KPromptTokens, 15000),        // $15/M
				line(domainmodel.Per1KCompletionTokens, 75000),    // $75/M
				line(domainmodel.Per1KCacheCreationTokens, 18750), // $18.75/M
				line(domainmodel.Per1KCacheReadTokens, 1500),      // $1.50/M
			)},
		},
	}
	src := NewDBSource(stub, time.Minute)

	got, ok := src.Lookup("claude-opus-4-6")
	if !ok {
		t.Fatal("expected ok=true for DB-seeded model")
	}
	// 15000 µUSD per 1K = 0.000015 USD per token
	wantPrompt := decimal.NewFromFloat(0.000015)
	if !got.PromptPrice.Equal(wantPrompt) {
		t.Errorf("PromptPrice = %s; want %s", got.PromptPrice, wantPrompt)
	}
	wantCacheRead := decimal.NewFromFloat(0.0000015)
	if !got.CacheReadPrice.Equal(wantCacheRead) {
		t.Errorf("CacheReadPrice = %s; want %s", got.CacheReadPrice, wantCacheRead)
	}
}

// TestDBSource_MissIsUnpriced: no hardcoded table stands behind the catalog,
// so a well-known model with no catalog row is unpriced.
func TestDBSource_MissIsUnpriced(t *testing.T) {
	stub := &stubLookup{rows: map[string][]*domainmodel.ProviderModel{}}
	src := NewDBSource(stub, time.Minute)

	got, ok, basis := src.LookupWithBasis("gpt-4o")
	if ok {
		t.Fatal("a model with no catalog row must be unpriced")
	}
	if basis != "fallback_estimate" || !got.PromptPrice.Equal(FallbackRate.PromptPrice) {
		t.Errorf("miss = %+v (%s); want FallbackRate with basis fallback_estimate", got, basis)
	}
}

// TestDBSource_NilServicePricesNothing: a build with no catalog wired answers
// unpriced instead of panicking.
func TestDBSource_NilServicePricesNothing(t *testing.T) {
	if _, ok := NewDBSource(nil, time.Minute).Lookup("gpt-4o"); ok {
		t.Fatal("a DBSource with no service must price nothing")
	}
}

type failingLookup struct{ calls int }

func (f *failingLookup) FindByModelKey(context.Context, string) ([]*domainmodel.ProviderModel, error) {
	f.calls++
	return nil, errors.New("connection refused")
}

// TestDBSource_ReadFailureIsNotCached: a failed catalog read estimates at the
// fallback rate for that call only. Caching it would misprice every model for
// the whole TTL after a momentary blip.
func TestDBSource_ReadFailureIsNotCached(t *testing.T) {
	stub := &failingLookup{}
	src := NewDBSource(stub, time.Minute)

	for i := 0; i < 3; i++ {
		if _, ok := src.Lookup("claude-haiku-4-5"); ok {
			t.Fatal("a failed read must not price the model")
		}
	}
	if stub.calls != 3 {
		t.Errorf("expected every lookup to retry the read, got %d calls", stub.calls)
	}
}

func TestDBSource_CachesLookups(t *testing.T) {
	stub := &stubLookup{
		rows: map[string][]*domainmodel.ProviderModel{
			"claude-haiku-4-5": {activeRow("claude-haiku-4-5",
				line(domainmodel.Per1KPromptTokens, 1000),     // $1/M
				line(domainmodel.Per1KCompletionTokens, 5000), // $5/M
			)},
		},
	}
	src := NewDBSource(stub, time.Minute)

	for i := 0; i < 10; i++ {
		_, _ = src.Lookup("claude-haiku-4-5")
	}
	if stub.calls != 1 {
		t.Errorf("expected 1 DB call across 10 lookups (cache hit), got %d", stub.calls)
	}

	src.Invalidate()
	_, _ = src.Lookup("claude-haiku-4-5")
	if stub.calls != 2 {
		t.Errorf("expected DB re-fetch after Invalidate, got total calls=%d", stub.calls)
	}
}

func TestDBSource_InactiveRowsAreSkipped(t *testing.T) {
	inactive := &domainmodel.ProviderModel{
		ModelPublicID: "x",
		Active:        false,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{
			line(domainmodel.Per1KPromptTokens, 999999),
		}},
	}
	stub := &stubLookup{rows: map[string][]*domainmodel.ProviderModel{"x": {inactive}}}
	src := NewDBSource(stub, time.Minute)

	got, _ := src.Lookup("x")
	// Inactive row ignored, so the model is unpriced: FallbackRate.
	if !got.PromptPrice.Equal(FallbackRate.PromptPrice) {
		t.Errorf("expected fallback rate, got %s", got.PromptPrice)
	}
}

// Every registered invalidator runs, so the DBSource cache and the offering
// price resolver are both cleared by one price write.
func TestAddCacheInvalidatorRunsEveryRegisteredFunction(t *testing.T) {
	t.Cleanup(func() { SetCacheInvalidator(nil) })
	var first, second int
	SetCacheInvalidator(func() { first++ })
	AddCacheInvalidator(func() { second++ })
	if OnPricingUpdated == nil {
		t.Fatal("OnPricingUpdated is nil after two registrations")
	}
	OnPricingUpdated()
	if first != 1 || second != 1 {
		t.Fatalf("invalidators ran %d and %d times; want 1 and 1", first, second)
	}

	// SetCacheInvalidator keeps its meaning: it replaces what was registered.
	var third int
	SetCacheInvalidator(func() { third++ })
	OnPricingUpdated()
	if first != 1 || second != 1 || third != 1 {
		t.Fatalf("after SetCacheInvalidator ran %d, %d, %d; want 1, 1, 1", first, second, third)
	}
}

// With nothing registered OnPricingUpdated stays nil, so callers' nil checks
// keep working.
func TestOnPricingUpdatedNilWithNothingRegistered(t *testing.T) {
	t.Cleanup(func() { SetCacheInvalidator(nil) })
	SetCacheInvalidator(nil)
	if OnPricingUpdated != nil {
		t.Fatal("OnPricingUpdated is set with nothing registered")
	}
	AddCacheInvalidator(nil)
	if OnPricingUpdated != nil {
		t.Fatal("AddCacheInvalidator(nil) registered something")
	}
}
