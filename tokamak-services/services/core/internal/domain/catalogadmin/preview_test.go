package catalogadmin

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

type previewUsage struct {
	rows      []offeringprice.UsageRow
	offerings []uint
	fallbacks []offeringprice.FallbackKey
}

func (u *previewUsage) UsageForOfferings(_ context.Context, offeringIDs []uint, fallbacks []offeringprice.FallbackKey, _ time.Time) ([]offeringprice.UsageRow, error) {
	u.offerings, u.fallbacks = offeringIDs, fallbacks
	return u.rows, nil
}

// One provider serves the model through two offerings at different prices.
// Previewing an override on either one leaves the provider's decision-less
// rows out and counts them, because no one price applies to them.
func TestPreviewPriceExcludesAmbiguousFallbackRows(t *testing.T) {
	h := newHarness(t)
	sibling := h.s.offerings[11]
	sibling.ProviderID = 70 // offerings 10 and 11 now share provider 70
	h.s.offerings[11] = sibling
	if _, err := h.svc.AppendSellPrice(ctx(), "5", h.modelID, nil, prompt(2000), "default"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AppendSellPrice(ctx(), "5", h.modelID, uptr(11), prompt(7000), "override"); err != nil {
		t.Fatal(err)
	}
	usage := &previewUsage{rows: []offeringprice.UsageRow{
		// Chosen by offering 11 through a routing decision.
		{ChosenOfferingID: uptr(11), PromptTokens: 1000, Settled: true, RecordedUSD: decimal.RequireFromString("0.007")},
		// No decision, provider 70: offering 10 or 11, at 2000 or 7000.
		{ProviderID: uptr(70), ModelKey: "acme/m", PromptTokens: 1000, Settled: true, RecordedUSD: decimal.RequireFromString("0.5")},
		{ProviderID: uptr(70), ModelKey: "acme/m", PromptTokens: 1000, Settled: true, RecordedUSD: decimal.RequireFromString("0.5")},
		{ProviderID: uptr(70), ModelKey: "acme/m", PromptTokens: 1000, Settled: true, RecordedUSD: decimal.RequireFromString("0.5")},
	}}
	h.svc.previewer = offeringprice.NewPreviewer(usage)

	res, ids, err := h.svc.PreviewPrice(ctx(), h.modelID, uptr(11), prompt(9000))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != 11 || len(usage.offerings) != 1 || usage.offerings[0] != 11 {
		t.Fatalf("affected %v, usage read for %v; want offering 11 only", ids, usage.offerings)
	}
	if res.AmbiguousFallbackRows != 3 || res.Rows != 1 || res.FallbackRows != 0 {
		t.Fatalf("ambiguous %d, rows %d, fallback %d; want 3, 1, 0", res.AmbiguousFallbackRows, res.Rows, res.FallbackRows)
	}
	// Only the decision row: 1000 tokens at $0.007/1K now, $0.009/1K proposed.
	for name, pair := range map[string][2]decimal.Decimal{
		"OldTotal":     {res.OldTotal, decimal.RequireFromString("0.007")},
		"NewTotal":     {res.NewTotal, decimal.RequireFromString("0.009")},
		"ChargedTotal": {res.ChargedTotal, decimal.RequireFromString("0.007")},
	} {
		if !pair[0].Equal(pair[1]) {
			t.Fatalf("%s = %s; want %s", name, pair[0], pair[1])
		}
	}

	// The default preview covers offering 10, the sibling with no override:
	// the same rows are just as ambiguous.
	usage.rows = usage.rows[1:]
	res, _, err = h.svc.PreviewPrice(ctx(), h.modelID, nil, prompt(3000))
	if err != nil {
		t.Fatal(err)
	}
	if res.AmbiguousFallbackRows != 3 || res.Rows != 0 || !res.OldTotal.IsZero() {
		t.Fatalf("default preview: ambiguous %d, rows %d, old %s; want 3, 0, 0", res.AmbiguousFallbackRows, res.Rows, res.OldTotal)
	}
}

// Two offerings of one provider at the same price leave its decision-less
// rows unambiguous: they are re-rated as before.
func TestPreviewPriceKeepsFallbackRowsAtOnePrice(t *testing.T) {
	h := newHarness(t)
	sibling := h.s.offerings[11]
	sibling.ProviderID = 70
	h.s.offerings[11] = sibling
	if _, err := h.svc.AppendSellPrice(ctx(), "5", h.modelID, nil, prompt(2000), "default"); err != nil {
		t.Fatal(err)
	}
	usage := &previewUsage{rows: []offeringprice.UsageRow{{ProviderID: uptr(70), ModelKey: "acme/m", PromptTokens: 1000}}}
	h.svc.previewer = offeringprice.NewPreviewer(usage)

	res, _, err := h.svc.PreviewPrice(ctx(), h.modelID, nil, prompt(3000))
	if err != nil {
		t.Fatal(err)
	}
	if res.AmbiguousFallbackRows != 0 || res.Rows != 1 || res.FallbackRows != 1 || !res.NewTotal.Equal(decimal.RequireFromString("0.003")) {
		t.Fatalf("ambiguous %d, rows %d, fallback %d, new %s; want 0, 1, 1, 0.003", res.AmbiguousFallbackRows, res.Rows, res.FallbackRows, res.NewTotal)
	}
}

// Each affected offering's own routing key reaches the usage reader with its
// provider, so fallback rows recorded under a key other than the model's
// public id are read.
func TestPreviewPricePassesEachOfferingsKey(t *testing.T) {
	h := newHarness(t)
	alt := h.s.offerings[11]
	alt.ModelPublicID = "acme/m-legacy"
	h.s.offerings[11] = alt
	if _, err := h.svc.AppendSellPrice(ctx(), "5", h.modelID, nil, prompt(2000), "default"); err != nil {
		t.Fatal(err)
	}
	usage := &previewUsage{}
	h.svc.previewer = offeringprice.NewPreviewer(usage)
	if _, _, err := h.svc.PreviewPrice(ctx(), h.modelID, nil, prompt(3000)); err != nil {
		t.Fatal(err)
	}
	want := map[offeringprice.FallbackKey]bool{
		{ProviderID: 70, ModelKey: "acme/m"}: true, {ProviderID: 71, ModelKey: "acme/m-legacy"}: true, {ProviderID: 72, ModelKey: "acme/m"}: true,
	}
	if len(usage.fallbacks) != len(want) {
		t.Fatalf("fallbacks %v; want %v", usage.fallbacks, want)
	}
	for _, f := range usage.fallbacks {
		if !want[f] {
			t.Fatalf("fallbacks %v; want %v", usage.fallbacks, want)
		}
	}
}

// The preview's affected offerings are the ones the write reprices: a
// default skips an inheritor with no legacy price, as its mirror does, and
// an override names its offering even when it has none.
func TestPreviewPriceAffectsWhatTheWriteMirrors(t *testing.T) {
	h := newHarness(t)
	unpriced := h.s.offerings[11]
	unpriced.Pricing = domainmodel.Pricing{}
	h.s.offerings[11] = unpriced
	h.svc.previewer = offeringprice.NewPreviewer(&previewUsage{})

	_, ids, err := h.svc.PreviewPrice(ctx(), h.modelID, nil, prompt(100))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []uint{10, 12}) {
		t.Fatalf("default preview affects %v; want [10 12]", ids)
	}
	before := map[uint]domainmodel.Pricing{}
	for id, pm := range h.s.offerings {
		before[id] = pm.Pricing
	}
	if _, err := h.svc.AppendSellPrice(ctx(), "5", h.modelID, nil, prompt(100), "default"); err != nil {
		t.Fatal(err)
	}
	written := []uint{}
	for _, id := range h.offerings {
		if domainmodel.PricingHash(h.s.offerings[id].Pricing.Lines) != domainmodel.PricingHash(before[id].Lines) {
			written = append(written, id)
		}
	}
	if !slices.Equal(written, ids) {
		t.Fatalf("the default wrote %v; the preview showed %v", written, ids)
	}

	_, ids, err = h.svc.PreviewPrice(ctx(), h.modelID, uptr(11), prompt(200))
	if err != nil || !slices.Equal(ids, []uint{11}) {
		t.Fatalf("override preview affects %v, %v; want [11]", ids, err)
	}
}

// Before cutover admission charges provider_models.pricing, so the preview's
// current price is that legacy rate, not the resolved sell price: an override
// equal to a legacy rate with no sell version shows no change. After cutover
// the resolved sell price is the baseline.
func TestPreviewPriceBaselineIsWhatAdmissionCharges(t *testing.T) {
	h := newHarness(t)
	legacy := h.s.offerings[10]
	legacy.Pricing = prompt(4000)
	h.s.offerings[10] = legacy
	usage := &previewUsage{rows: []offeringprice.UsageRow{{ChosenOfferingID: uptr(10), PromptTokens: 1000}}}
	h.svc.previewer = offeringprice.NewPreviewer(usage)

	res, _, err := h.svc.PreviewPrice(ctx(), h.modelID, uptr(10), prompt(4000))
	if err != nil {
		t.Fatal(err)
	}
	if !res.OldTotal.Equal(decimal.RequireFromString("0.004")) || !res.Difference.IsZero() {
		t.Fatalf("pre-cutover: old %s, difference %s; want 0.004, 0", res.OldTotal, res.Difference)
	}

	// With a sell version different from the legacy rate, the legacy rate
	// is still the baseline before cutover.
	h.s.sells = append(h.s.sells, domainmodel.SellPriceVersion{ID: 900, ModelCatalogID: h.modelID, ProviderModelID: uptr(10), Price: prompt(6000)})
	if res, _, err = h.svc.PreviewPrice(ctx(), h.modelID, uptr(10), prompt(5000)); err != nil {
		t.Fatal(err)
	}
	if !res.OldTotal.Equal(decimal.RequireFromString("0.004")) || !res.Difference.Equal(decimal.RequireFromString("0.001")) {
		t.Fatalf("pre-cutover with a sell version: old %s, difference %s; want 0.004, 0.001", res.OldTotal, res.Difference)
	}

	h.cutover = true
	if res, _, err = h.svc.PreviewPrice(ctx(), h.modelID, uptr(10), prompt(5000)); err != nil {
		t.Fatal(err)
	}
	if !res.OldTotal.Equal(decimal.RequireFromString("0.006")) || !res.Difference.Equal(decimal.RequireFromString("-0.001")) {
		t.Fatalf("after cutover: old %s, difference %s; want 0.006, -0.001", res.OldTotal, res.Difference)
	}
}

// Before cutover admission prices a serving row with no legacy price at the
// model-wide rate of its key: the highest amount per unit across the active
// rows. Its traffic is re-rated at that rate before and after the write, so
// raising a cheaper offering below the dearest one shows no change for it,
// and raising the dearest moves it.
func TestPreviewPriceUnpricedRowUsesModelWideRate(t *testing.T) {
	h := newHarness(t)
	set := func(id uint, p domainmodel.Pricing, active bool) {
		pm := h.s.offerings[id]
		pm.Pricing, pm.Active = p, active
		h.s.offerings[id] = pm
	}
	set(10, prompt(1000), true)
	set(11, domainmodel.Pricing{}, true) // serves at the model-wide rate
	set(12, prompt(3000), true)
	usage := &previewUsage{rows: []offeringprice.UsageRow{{ChosenOfferingID: uptr(11), PromptTokens: 1000}}}
	h.svc.previewer = offeringprice.NewPreviewer(usage)

	// 10 goes from 1000 to 2000; the dearest active row still prices 3000.
	res, ids, err := h.svc.PreviewPrice(ctx(), h.modelID, uptr(10), prompt(2000))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []uint{10}) || slices.Contains(usage.offerings, 11) {
		t.Fatalf("affected %v, usage read for %v; offering 11's rate does not move", ids, usage.offerings)
	}
	if res.Rows != 0 || !res.Difference.IsZero() {
		t.Fatalf("rows %d, difference %s; want 0, 0", res.Rows, res.Difference)
	}

	// 12, the dearest, goes to 5000: the rate 11 is charged moves with it.
	res, ids, err = h.svc.PreviewPrice(ctx(), h.modelID, uptr(12), prompt(5000))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []uint{12}) || !slices.Contains(usage.offerings, 11) {
		t.Fatalf("affected %v, usage read for %v; want 11's traffic re-rated", ids, usage.offerings)
	}
	if res.Rows != 1 || !res.OldTotal.Equal(decimal.RequireFromString("0.003")) || !res.NewTotal.Equal(decimal.RequireFromString("0.005")) {
		t.Fatalf("rows %d, old %s, new %s; want 1, 0.003, 0.005", res.Rows, res.OldTotal, res.NewTotal)
	}

	// 12 drops below 10: the model-wide rate falls to 10's 1000.
	if res, _, err = h.svc.PreviewPrice(ctx(), h.modelID, uptr(12), prompt(500)); err != nil {
		t.Fatal(err)
	}
	if !res.NewTotal.Equal(decimal.RequireFromString("0.001")) {
		t.Fatalf("new %s; want 0.001, 10's rate", res.NewTotal)
	}
}

// The bot's scenario for N4: raising the rates of the dearest
// offering, on a disabled provider, moves the model-wide rate of acme/m,
// which admission charges every unpriced row serving the key, also one of
// another model and one of no model. Their traffic is re-rated at the old
// and the new rate; offering ids still lists only the priced offering. A
// write that leaves the rate alone does not read their usage.
func TestPreviewPriceReratesUnpricedRowsOutsideTheModel(t *testing.T) {
	h := newHarness(t)
	set := func(id uint, p domainmodel.Pricing, active bool) {
		pm := h.s.offerings[id]
		pm.Pricing, pm.Active = p, active
		h.s.offerings[id] = pm
	}
	set(10, prompt(1000), true)
	set(11, prompt(3000), true)
	set(12, prompt(1000), false)
	h.svc.providers.(fakeProviders)[71].Active = false
	other := uint(2)
	h.s.offerings[40] = domainmodel.ProviderModel{ID: 40, ProviderID: 70, ModelCatalogID: &other, ModelPublicID: "acme/m",
		ProviderOriginalModelID: "m-other", Active: true}
	h.s.offerings[41] = domainmodel.ProviderModel{ID: 41, ProviderID: 72, ModelPublicID: "acme/m",
		ProviderOriginalModelID: "m-loose", Active: true}
	h.s.offerings[42] = domainmodel.ProviderModel{ID: 42, ProviderID: 72, ModelPublicID: "acme/other",
		ProviderOriginalModelID: "other", Active: true}
	usage := &previewUsage{rows: []offeringprice.UsageRow{
		{ChosenOfferingID: uptr(40), PromptTokens: 1000}, {ChosenOfferingID: uptr(41), PromptTokens: 1000}}}
	h.svc.previewer = offeringprice.NewPreviewer(usage)

	res, ids, err := h.svc.PreviewPrice(ctx(), h.modelID, uptr(11), prompt(5000))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []uint{11}) {
		t.Fatalf("affected %v; want only the priced offering 11", ids)
	}
	if !slices.Contains(usage.offerings, 40) || !slices.Contains(usage.offerings, 41) || slices.Contains(usage.offerings, 42) {
		t.Fatalf("usage read for %v; want the unpriced rows 40 and 41 of acme/m, not 42 of another key", usage.offerings)
	}
	if res.Rows != 2 || !res.OldTotal.Equal(decimal.RequireFromString("0.006")) || !res.NewTotal.Equal(decimal.RequireFromString("0.01")) {
		t.Fatalf("rows %d, old %s, new %s; want 2, 0.006, 0.01", res.Rows, res.OldTotal, res.NewTotal)
	}

	// 10 goes from 1000 to 2000; 11 still prices 3000: the rate is unmoved.
	if _, _, err := h.svc.PreviewPrice(ctx(), h.modelID, uptr(10), prompt(2000)); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(usage.offerings, 40) || slices.Contains(usage.offerings, 41) {
		t.Fatalf("usage read for %v; the rate of acme/m does not move", usage.offerings)
	}
}
