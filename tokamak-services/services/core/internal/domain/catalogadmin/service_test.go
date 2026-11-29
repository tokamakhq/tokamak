package catalogadmin

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

type harness struct {
	svc       *Service
	s         *store
	events    *[]string
	cutover   bool
	modelID   uint
	offerings []uint
}

// prompt is a text price charging amount per 1K prompt and per 1K completion
// tokens: both are units text admission requires (domainmodel.PricesRequiredUnits).
func prompt(amount domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: amount, Currency: "USD"},
	}}
}

// newHarness is a live model "acme/m" (id 1) with three offerings on active
// providers: 10 and 11 active, 12 inactive. No sell or cost versions yet;
// each offering has a legacy price of 1, as a backfilled key that was billable
// before has.
func newHarness(t *testing.T) *harness {
	t.Helper()
	events := &[]string{}
	s := newStore(events)
	h := &harness{s: s, events: events, modelID: 1, offerings: []uint{10, 11, 12}}
	live := true
	s.models[1] = domainmodel.ModelCatalog{ID: 1, PublicID: "acme/m", ModelDisplayName: "M", Lifecycle: domainmodel.LifecycleLive, Active: &live}
	modelID := uint(1)
	for i, id := range h.offerings {
		pos := i + 1
		s.offerings[id] = domainmodel.ProviderModel{
			ID: id, ProviderID: uint(70 + i), ModelCatalogID: &modelID, ModelPublicID: "acme/m",
			ModelDisplayName: "M", ProviderOriginalModelID: "m", Active: id != 12, RoutePosition: &pos,
			PricingSource: domainmodel.PricingSourceSynced, Pricing: prompt(1),
		}
	}
	providers := fakeProviders{}
	for i := range h.offerings {
		providers[uint(70+i)] = &domainmodel.Provider{ID: uint(70 + i), Active: true, Kind: domainmodel.ProviderCustom, DisplayName: "P"}
	}
	h.svc = NewService(Deps{
		Repos: reposOf(s), UnitOfWork: fakeUoW{s}, Audit: fakeAudit{events},
		Invalidate:       func() { *events = append(*events, "invalidate") },
		Providers:        providers,
		Aliases:          fakeAliases{"taken-alias": "acme/other"},
		Previewer:        offeringprice.NewPreviewer(nil),
		CostEditsAllowed: func() bool { return h.cutover },
		NewPublicID:      func() (string, error) { return "pmdl_new", nil },
	})
	return h
}

func ctx() context.Context { return context.Background() }

func uptr(v uint) *uint { return &v }

// assertMirror checks that every offering's pricing equals its resolved sell
// price (empty when not priced) and is marked manual.
func (h *harness) assertMirror(t *testing.T) {
	t.Helper()
	var offerings []*domainmodel.ProviderModel
	for _, pm := range h.s.offerings {
		cp := pm
		offerings = append(offerings, &cp)
	}
	resolved, err := offeringprice.Load(ctx(), reposOf(h.s).Prices, offerings)
	if err != nil {
		t.Fatal(err)
	}
	for _, pm := range offerings {
		r := resolved[pm.ID]
		if !r.SellPriced {
			continue // left alone: see TestMirrorLeavesUnpricedSiblingsAlone
		}
		want := r.Sell
		if domainmodel.PricingHash(pm.Pricing.Lines) != domainmodel.PricingHash(want.Lines) {
			t.Fatalf("offering %d mirrors %+v; its resolved sell price is %+v", pm.ID, pm.Pricing, want)
		}
		if pm.PricingSource != domainmodel.PricingSourceManual {
			t.Fatalf("offering %d mirror is not marked manual", pm.ID)
		}
	}
}

func (h *harness) openLegacy(id uint) *domainmodel.CostVersion {
	for i := range h.s.costs {
		c := h.s.costs[i]
		if c.ProviderModelID == id && c.Source == domainmodel.CostSourceLegacy && c.SupersededAt == nil {
			return &c
		}
	}
	return nil
}

func requireType(t *testing.T, err error, typ platformerrors.ErrorType) {
	t.Helper()
	if !platformerrors.IsErrorType(err, typ) {
		t.Fatalf("error %v; want type %s", err, typ)
	}
}

func TestMirrorFollowsEverySellPriceWrite(t *testing.T) {
	h := newHarness(t)

	// A default reaches every inheriting offering.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	h.assertMirror(t)
	for _, id := range h.offerings {
		if got := h.s.offerings[id].Pricing; len(got.Lines) != 2 || got.Lines[0].Amount != 100 {
			t.Fatalf("offering %d mirrors %+v after the default; want 100", id, got)
		}
	}

	// An override reaches its offering only.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(300), "premium"); err != nil {
		t.Fatal(err)
	}
	h.assertMirror(t)

	// A new default changes the inheriting offerings, not the overridden one.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(150), "reprice"); err != nil {
		t.Fatal(err)
	}
	h.assertMirror(t)
	if h.s.offerings[10].Pricing.Lines[0].Amount != 150 || h.s.offerings[12].Pricing.Lines[0].Amount != 150 ||
		h.s.offerings[11].Pricing.Lines[0].Amount != 300 {
		t.Fatalf("after the new default: 10=%v 11=%v 12=%v; want 150, 300, 150",
			h.s.offerings[10].Pricing, h.s.offerings[11].Pricing, h.s.offerings[12].Pricing)
	}

	// Closing the override returns the offering to the default.
	if _, err := h.svc.CloseSellOverride(ctx(), "5", 11, "back to default"); err != nil {
		t.Fatal(err)
	}
	h.assertMirror(t)
	if h.s.offerings[11].Pricing.Lines[0].Amount != 150 {
		t.Fatalf("after closing the override offering 11 mirrors %v; want 150", h.s.offerings[11].Pricing)
	}

	// Activating an offering mirrors too.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Active: ptrBool(true)}, "enable"); err != nil {
		t.Fatal(err)
	}
	h.assertMirror(t)
}

func ptrBool(v bool) *bool { return &v }

func TestCloseSellOverrideWithNoOverrideConflicts(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.CloseSellOverride(ctx(), "5", 10, "nothing")
	requireType(t, err, platformerrors.ErrorTypeConflict)
}

// expected_open_version_id guards each target separately: 0 means none open,
// a stale id is a conflict that writes nothing, nil skips the check.
func TestAppendSellPriceChecksTheExpectedOpenVersion(t *testing.T) {
	h := newHarness(t)
	def, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, nil, uptr(0), nil, prompt(100), "launch")
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, nil, uptr(0), nil, prompt(110), "stale: one is open")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	// The override target has no open version yet, whatever the default is.
	_, err = h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, uptr(11), uptr(def.ID), nil, prompt(300), "wrong target")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	ov, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, uptr(11), uptr(0), nil, prompt(300), "premium")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, nil, uptr(def.ID), nil, prompt(150), "reprice"); err != nil {
		t.Fatal(err)
	}
	// An automated write that inspected the first default loses to the reprice.
	_, err = h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, nil, uptr(def.ID), nil, prompt(120), "automated")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if h.s.offerings[10].Pricing.Lines[0].Amount != 150 {
		t.Fatalf("a refused write changed the mirror: %v", h.s.offerings[10].Pricing)
	}
	if _, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, uptr(11), uptr(ov.ID), nil, prompt(310), "override"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, nil, nil, nil, prompt(160), "unchecked"); err != nil {
		t.Fatal(err)
	}
}

// Closing an override takes the same expected-version check as an append: a
// confirmation opened on override A does not close override B, published
// after it, and the offering keeps B's price; one opened on B closes it. A
// close of an already closed override is stale too, and nil skips the check.
func TestCloseSellOverrideChecksTheExpectedOpenVersion(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	a, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(300), "premium")
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(310), "premium, revised")
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.CloseSellOverrideIfOpen(ctx(), "5", 11, uptr(a.ID), "back to default")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("got %v; want the stale-version conflict", err)
	}
	if got := h.s.offerings[11].Pricing.Lines[0].Amount; got != 310 {
		t.Fatalf("a stale close moved offering 11 to %d; want 310", got)
	}
	if id, _ := openSellVersionID(ctx(), reposOf(h.s), 1, uptr(11)); id != b.ID {
		t.Fatalf("a stale close left open version %d; want %d", id, b.ID)
	}
	if _, err := h.svc.CloseSellOverrideIfOpen(ctx(), "5", 11, uptr(b.ID), "back to default"); err != nil {
		t.Fatal(err)
	}
	if got := h.s.offerings[11].Pricing.Lines[0].Amount; got != 100 {
		t.Fatalf("after the close offering 11 mirrors %d; want 100", got)
	}
	_, err = h.svc.CloseSellOverrideIfOpen(ctx(), "5", 11, uptr(b.ID), "again")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("got %v; want the stale-version conflict", err)
	}
}

func TestSellPriceBeforeCutoverAppendsLegacyCosts(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	for _, id := range h.offerings {
		c := h.openLegacy(id)
		if c == nil || c.Price.Lines[0].Amount != 100 || c.CreatedBy == nil || *c.CreatedBy != 5 {
			t.Fatalf("offering %d open legacy cost %+v; want 100 by user 5", id, c)
		}
	}
	// An unchanged sell price appends no second legacy version.
	before := len(h.s.costs)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(100), "same price"); err != nil {
		t.Fatal(err)
	}
	if len(h.s.costs) != before {
		t.Fatalf("an unchanged sell price appended %d cost versions", len(h.s.costs)-before)
	}

	// After cutover a sell price leaves costs alone.
	h.cutover = true
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(500), "after cutover"); err != nil {
		t.Fatal(err)
	}
	if c := h.openLegacy(10); c.Price.Lines[0].Amount != 100 {
		t.Fatalf("after cutover the legacy cost moved to %v", c.Price)
	}
}

func TestManualCostRefusedBeforeCutover(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.AppendManualCost(ctx(), "5", 10, prompt(40), "negotiated")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.RevertCostToSynced(ctx(), "5", 10, "revert")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if len(h.s.costs) != 0 {
		t.Fatalf("a refused cost edit wrote %d versions", len(h.s.costs))
	}

	h.cutover = true
	v, err := h.svc.AppendManualCost(ctx(), "5", 10, prompt(40), "negotiated")
	if err != nil || v.Source != domainmodel.CostSourceManual {
		t.Fatalf("after cutover AppendManualCost = %+v, %v", v, err)
	}
	if _, err := h.svc.RevertCostToSynced(ctx(), "5", 10, "revert"); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.RevertCostToSynced(ctx(), "5", 10, "again")
	requireType(t, err, platformerrors.ErrorTypeConflict)
}

func TestLastEligibleOfferingCannotBePausedOrDeactivated(t *testing.T) {
	h := newHarness(t)
	// 10 and 11 are eligible: pausing one is fine.
	pm, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	if err != nil || pm.PausedAt == nil || pm.PausedReason != domainmodel.PausedReasonAdmin || !pm.Active {
		t.Fatalf("pausing offering 10 = %+v, %v", pm, err)
	}
	// 11 is now the last eligible offering.
	_, err = h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Active: ptrBool(false)}, "off")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !h.s.offerings[11].Active || h.s.offerings[11].PausedAt != nil {
		t.Fatal("a refused change still changed offering 11")
	}
	// Resuming 10 makes 11 pausable again.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(false)}, "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatal(err)
	}

	// A model that is not live has no floor.
	m := h.s.models[1]
	off := false
	m.Lifecycle, m.Active = domainmodel.LifecycleRetired, &off
	h.s.models[1] = m
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Active: ptrBool(false)}, "off"); err != nil {
		t.Fatal(err)
	}
}

// The floor is per model key: inference resolves by key, so an eligible
// offering under another key of the same model does not let the key's only
// eligible offering be paused or deactivated.
func TestLastEligibleOfferingOfEachModelKeyCannotBePaused(t *testing.T) {
	h := newHarness(t)
	pm := h.s.offerings[11]
	pm.ModelPublicID = "acme/m-legacy"
	h.s.offerings[11] = pm
	// 10 and 11 are both eligible but serve different keys.
	_, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Active: ptrBool(false)}, "off")
	requireType(t, err, platformerrors.ErrorTypeConflict)

	// An eligible same-key offering is a replacement.
	twelve := h.s.offerings[12]
	twelve.ModelPublicID, twelve.Active = "acme/m-legacy", true
	h.s.offerings[12] = twelve
	if _, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatal(err)
	}
}

func TestPublicIDLockedAfterDraft(t *testing.T) {
	h := newHarness(t)
	newID := "acme/renamed"
	_, err := h.svc.UpdateModel(ctx(), "5", 1, ModelAttributes{PublicID: &newID}, "rename")
	requireType(t, err, platformerrors.ErrorTypeConflict)

	m := h.s.models[1]
	m.Lifecycle = domainmodel.LifecycleDraft
	h.s.models[1] = m
	got, err := h.svc.UpdateModel(ctx(), "5", 1, ModelAttributes{PublicID: &newID}, "rename")
	if err != nil || got.PublicID != newID {
		t.Fatalf("renaming a draft = %+v, %v", got, err)
	}
	for _, id := range h.offerings {
		if h.s.offerings[id].ModelPublicID != newID {
			t.Fatalf("offering %d still keyed %q after the rename", id, h.s.offerings[id].ModelPublicID)
		}
	}
	// The same id is a no-op, not a conflict, even after draft.
	m = h.s.models[1]
	m.Lifecycle = domainmodel.LifecycleLive
	h.s.models[1] = m
	name := "Renamed"
	if _, err := h.svc.UpdateModel(ctx(), "5", 1, ModelAttributes{PublicID: &newID, DisplayName: &name}, "label"); err != nil {
		t.Fatal(err)
	}
}

func TestCacheAndAuditOnlyAfterCommit(t *testing.T) {
	h := newHarness(t)
	h.s.failMirror = true
	before := domainmodel.CatalogVersion()
	_, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch")
	if err == nil {
		t.Fatal("a failed mirror write did not fail the price write")
	}
	if !slices.Equal(*h.events, []string{"rollback"}) {
		t.Fatalf("events after a failed write: %v; want only the rollback", *h.events)
	}
	if len(h.s.sells) != 0 {
		t.Fatal("the rolled-back sell price was kept")
	}
	if domainmodel.CatalogVersion() != before {
		t.Fatal("a failed write noted a catalog write")
	}

	h.s.failMirror = false
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	want := []string{"rollback", "commit", "invalidate", "audit:" + ActionSellPriceAppend}
	if !slices.Equal(*h.events, want) {
		t.Fatalf("events %v; want %v", *h.events, want)
	}
	if domainmodel.CatalogVersion() == before {
		t.Fatal("a committed write did not note a catalog write")
	}
}

func TestCreateModelIsADraftAndRefusesTakenIDs(t *testing.T) {
	h := newHarness(t)
	id := "acme/new"
	m, err := h.svc.CreateModel(ctx(), "5", CreateModelInput{
		ModelAttributes: ModelAttributes{PublicID: &id}, DefaultPrice: ptrPrice(prompt(10)), Reason: "new",
	})
	if err != nil || m.Lifecycle != domainmodel.LifecycleDraft || m.Active == nil || *m.Active {
		t.Fatalf("CreateModel = %+v, %v; want an inactive draft", m, err)
	}
	if len(h.s.sells) != 1 || h.s.sells[0].ModelCatalogID != m.ID || h.s.sells[0].ProviderModelID != nil {
		t.Fatalf("default price versions %+v", h.s.sells)
	}
	for _, taken := range []string{"acme/m", "taken-alias"} {
		taken := taken
		_, err := h.svc.CreateModel(ctx(), "5", CreateModelInput{ModelAttributes: ModelAttributes{PublicID: &taken}, Reason: "dup"})
		requireType(t, err, platformerrors.ErrorTypeConflict)
	}
	_, err = h.svc.CreateModel(ctx(), "5", CreateModelInput{ModelAttributes: ModelAttributes{PublicID: &id}})
	requireType(t, err, platformerrors.ErrorTypeValidation)
}

func ptrPrice(p domainmodel.Pricing) *domainmodel.Pricing { return &p }

func TestChangeLifecycleRunsTheGoLiveCheck(t *testing.T) {
	h := newHarness(t)
	m := h.s.models[1]
	m.Lifecycle = domainmodel.LifecycleDraft
	h.s.models[1] = m
	_, _, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleLive, "launch")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	var gl *GoLiveError
	if !errorsAs(err, &gl) || len(gl.Blocks) == 0 {
		t.Fatalf("go-live refusal %v carries no blocks", err)
	}
	if h.s.models[1].Lifecycle != domainmodel.LifecycleDraft {
		t.Fatal("a refused go-live changed the lifecycle")
	}

	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "price"); err != nil {
		t.Fatal(err)
	}
	got, warnings, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleLive, "launch")
	if err != nil || got.Lifecycle != domainmodel.LifecycleLive || len(warnings) != 0 {
		t.Fatalf("go-live = %+v, %v, %v", got, warnings, err)
	}
	if !*h.s.models[1].Active {
		t.Fatal("a live model is not active")
	}
	_, _, err = h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleDraft, "back")
	requireType(t, err, platformerrors.ErrorTypeValidation)
}

func TestMapDiscoveredPlacesTheOfferingLast(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "price"); err != nil {
		t.Fatal(err)
	}
	limits := domainmodel.TokenLimits{ContextLength: 1000, MaxCompletionTokens: 100}
	h.s.discovered[50] = domainmodel.DiscoveredModel{ID: 50, ProviderID: 99, UpstreamModelID: "m-upstream",
		Raw: json.RawMessage(`{"id":"m-upstream","display_name":"Upstream M"}`), ReportedLimits: &limits}
	_, err := h.svc.MapDiscovered(ctx(), "5", 1, 50, true, "add")
	requireType(t, err, platformerrors.ErrorTypeNotFound) // provider 99 does not exist

	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	pm, err := h.svc.MapDiscovered(ctx(), "5", 1, 50, true, "add")
	if err != nil {
		t.Fatal(err)
	}
	stored := h.s.offerings[pm.ID]
	if stored.ModelPublicID != "acme/m" || stored.ProviderOriginalModelID != "m-upstream" || !stored.Active ||
		stored.RoutePosition == nil || *stored.RoutePosition != 4 || stored.TokenLimits == nil ||
		stored.TokenLimits.ContextLength != 1000 || stored.PublicID != "pmdl_new" {
		t.Fatalf("mapped offering %+v", stored)
	}
	if d := h.s.discovered[50]; d.ProviderModelID == nil || *d.ProviderModelID != pm.ID {
		t.Fatalf("discovered row not marked mapped: %+v", d)
	}
	h.assertMirror(t)
	_, err = h.svc.MapDiscovered(ctx(), "5", 1, 50, true, "again")
	requireType(t, err, platformerrors.ErrorTypeConflict)
}

// A discovered row whose listing text does not fit the offering's columns
// still maps: the display name is cut on a rune boundary and NUL bytes are
// dropped, as sync bounds an exact match.
func TestMapDiscoveredBoundsTheListingText(t *testing.T) {
	h := newHarness(t)
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	long := strings.Repeat("é", 256)
	raw, err := json.Marshal(map[string]any{"id": "m-long", "display_name": long})
	if err != nil {
		t.Fatal(err)
	}
	h.s.discovered[54] = domainmodel.DiscoveredModel{ID: 54, ProviderID: 99, UpstreamModelID: "m-long", Raw: raw}
	pm, err := h.svc.MapDiscovered(ctx(), "5", 1, 54, false, "add")
	if err != nil {
		t.Fatal(err)
	}
	name := h.s.offerings[pm.ID].ModelDisplayName
	if utf8.RuneCountInString(name) != 255 || !utf8.ValidString(name) || name != strings.Repeat("é", 255) {
		t.Fatalf("display name not bounded to 255 characters: %d characters, %d bytes", utf8.RuneCountInString(name), len(name))
	}
}

// A provider renamed the model: the replacement upstream id cannot become a
// new offering, because offering 10 holds the provider's slot for the key,
// but mapping it onto offering 10 replaces the id 10 forwards and keeps its
// public route, prices, order and state.
func TestRemapDiscoveredReplacesTheUpstreamID(t *testing.T) {
	h := newHarness(t)
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	before := h.s.offerings[10]
	before.MissedSyncs = 2
	h.s.offerings[10] = before
	h.s.discovered[51] = domainmodel.DiscoveredModel{ID: 51, ProviderID: 70, UpstreamModelID: "m-v2"}
	h.s.discovered[52] = domainmodel.DiscoveredModel{ID: 52, ProviderID: 99, UpstreamModelID: "m-v2"}
	h.s.discovered[53] = domainmodel.DiscoveredModel{ID: 53, ProviderID: 70, UpstreamModelID: "m", ProviderModelID: uptr(10)}

	_, err := h.svc.MapDiscovered(ctx(), "5", 1, 51, true, "add")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.RemapDiscovered(ctx(), "5", 1, 52, 10, "renamed")
	requireType(t, err, platformerrors.ErrorTypeValidation) // another provider's row
	_, err = h.svc.RemapDiscovered(ctx(), "5", 1, 51, 999, "renamed")
	requireType(t, err, platformerrors.ErrorTypeNotFound)
	_, err = h.svc.RemapDiscovered(ctx(), "5", 1, 51, 10, "")
	requireType(t, err, platformerrors.ErrorTypeValidation)

	*h.events = nil
	pm, err := h.svc.RemapDiscovered(ctx(), "5", 1, 51, 10, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	got := h.s.offerings[10]
	if pm.ID != 10 || got.ProviderOriginalModelID != "m-v2" || got.ModelPublicID != "acme/m" || got.MissedSyncs != 0 ||
		got.RoutePosition == nil || *got.RoutePosition != *before.RoutePosition || got.Active != before.Active ||
		domainmodel.PricingHash(got.Pricing.Lines) != domainmodel.PricingHash(before.Pricing.Lines) {
		t.Fatalf("remapped offering %+v; want only the upstream id and missed syncs changed from %+v", got, before)
	}
	if d := h.s.discovered[51]; d.ProviderModelID == nil || *d.ProviderModelID != 10 {
		t.Fatalf("discovered row not mapped to offering 10: %+v", d)
	}
	if d := h.s.discovered[53]; d.ProviderModelID != nil {
		t.Fatalf("the old upstream id's row still maps to the offering: %+v", d)
	}
	if !slices.Equal(*h.events, []string{"commit", "invalidate", "audit:" + ActionOfferingRemap}) {
		t.Fatalf("events %v", *h.events)
	}
	_, err = h.svc.RemapDiscovered(ctx(), "5", 1, 51, 11, "again")
	requireType(t, err, platformerrors.ErrorTypeConflict)
}

// An explicit pause of an offering sync already paused becomes an admin
// pause, so the next listing that includes it does not resume it.
func TestAdminPauseTakesOverASyncPause(t *testing.T) {
	h := newHarness(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	pm := h.s.offerings[11]
	pm.PausedAt, pm.PausedReason, pm.MissedSyncs = &at, domainmodel.PausedReasonMissedSyncs, 2
	h.s.offerings[11] = pm

	got, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "keep it off")
	if err != nil {
		t.Fatal(err)
	}
	stored := h.s.offerings[11]
	if stored.PausedReason != domainmodel.PausedReasonAdmin || stored.PausedAt == nil || !stored.PausedAt.Equal(at) ||
		got.PausedReason != domainmodel.PausedReasonAdmin {
		t.Fatalf("stored %+v, returned %+v; want an admin pause from %v", stored, got, at)
	}
}

func TestReorderNeedsAPermutation(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(300), "p"); err != nil {
		t.Fatal(err)
	}
	_, err := h.svc.Reorder(ctx(), "5", 1, []uint{10, 11}, "short")
	requireType(t, err, platformerrors.ErrorTypeValidation)
	_, err = h.svc.Reorder(ctx(), "5", 1, []uint{10, 10, 11}, "dup")
	requireType(t, err, platformerrors.ErrorTypeValidation)

	res, err := h.svc.Reorder(ctx(), "5", 1, []uint{12, 11, 10}, "prefer 11")
	if err != nil {
		t.Fatal(err)
	}
	if res.Before.OfferingID != 10 || res.After.OfferingID != 11 || res.After.Sell.Lines[0].Amount != 300 {
		t.Fatalf("reorder before %+v after %+v", res.Before, res.After)
	}
	if *h.s.offerings[12].RoutePosition != 1 || *h.s.offerings[10].RoutePosition != 3 {
		t.Fatal("positions not written")
	}
}

func errorsAs(err error, target **GoLiveError) bool { return errors.As(err, target) }

// An offering with a legacy price and no sell version keeps its price and
// price source when a sibling's price is written: the mirror only writes
// offerings it can price.
func TestMirrorLeavesUnpricedSiblingsAlone(t *testing.T) {
	h := newHarness(t)
	legacy := prompt(77)
	pm := h.s.offerings[10]
	pm.Pricing = legacy
	h.s.offerings[10] = pm

	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(300), "override only"); err != nil {
		t.Fatal(err)
	}
	got := h.s.offerings[10]
	if domainmodel.PricingHash(got.Pricing.Lines) != domainmodel.PricingHash(legacy.Lines) || got.PricingSource != domainmodel.PricingSourceSynced {
		t.Fatalf("unpriced sibling became %+v (%s); want its legacy price, synced", got.Pricing, got.PricingSource)
	}
	if h.openLegacy(10) != nil {
		t.Fatal("an unpriced sibling got a legacy cost")
	}
	if h.s.offerings[11].Pricing.Lines[0].Amount != 300 {
		t.Fatal("the overridden offering was not mirrored")
	}
}

// Closing the only override of an active offering on a live model with no
// default would leave it unpriced: refused, like go-live.
func TestCloseOnlyOverrideOfLiveActiveOfferingConflicts(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), prompt(300), "override"); err != nil {
		t.Fatal(err)
	}
	*h.events = nil
	_, err := h.svc.CloseSellOverride(ctx(), "5", 10, "close")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if h.s.offerings[10].Pricing.Lines[0].Amount != 300 || len(h.s.sells) != 1 || h.s.sells[0].SupersededAt != nil {
		t.Fatal("the refused close changed the override or the mirror")
	}
	if !slices.Equal(*h.events, []string{"rollback"}) {
		t.Fatalf("events %v; want only the rollback", *h.events)
	}

	// With the model retired the floor does not apply.
	m := h.s.models[1]
	off := false
	m.Lifecycle, m.Active = domainmodel.LifecycleRetired, &off
	h.s.models[1] = m
	if _, err := h.svc.CloseSellOverride(ctx(), "5", 10, "close"); err != nil {
		t.Fatal(err)
	}
}

// Activating an offering that would be unpriced on a live model is refused.
func TestActivateUnpricedOfferingOnLiveModelConflicts(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Active: ptrBool(true)}, "enable")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if h.s.offerings[12].Active {
		t.Fatal("the refused activation was kept")
	}
}

// Every write locks the model row first.
func TestWritesTakeTheModelLock(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Reorder(ctx(), "5", 1, []uint{11, 10, 12}, "r"); err != nil {
		t.Fatal(err)
	}
	if h.s.locks[1] != 3 {
		t.Fatalf("model locked %d times over three writes", h.s.locks[1])
	}
}

func TestMapOverDeletedOfferingConflicts(t *testing.T) {
	h := newHarness(t)
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	h.s.discovered[50] = domainmodel.DiscoveredModel{ID: 50, ProviderID: 99, UpstreamModelID: "m", Raw: json.RawMessage(`{}`)}
	h.s.deleted["99/acme/m"] = true
	_, err := h.svc.MapDiscovered(ctx(), "5", 1, 50, false, "add")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "deleted offering") {
		t.Fatalf("error %v does not say a deleted offering exists", err)
	}
}

func TestIgnoreIsIdempotent(t *testing.T) {
	h := newHarness(t)
	h.s.discovered[50] = domainmodel.DiscoveredModel{ID: 50, ProviderID: 70, UpstreamModelID: "x"}
	first, err := h.svc.IgnoreDiscovered(ctx(), "5", 50, "noise")
	if err != nil || first.IgnoredAt == nil {
		t.Fatalf("first ignore = %+v, %v", first, err)
	}
	at := *first.IgnoredAt
	*h.events = nil
	again, err := h.svc.IgnoreDiscovered(ctx(), "5", 50, "noise")
	if err != nil || !again.IgnoredAt.Equal(at) {
		t.Fatalf("repeat ignore = %+v, %v; want the first ignored_at", again, err)
	}
	for _, e := range *h.events {
		if strings.HasPrefix(e, "audit:") || e == "invalidate" {
			t.Fatalf("a repeat ignore wrote %v", *h.events)
		}
	}
}

// An admin resume restarts the missed-sync count, so the next sync does not
// pause the offering straight back.
func TestAdminResumeResetsMissedSyncs(t *testing.T) {
	h := newHarness(t)
	pm := h.s.offerings[10]
	at := time.Now()
	pm.PausedAt, pm.PausedReason, pm.MissedSyncs = &at, domainmodel.PausedReasonMissedSyncs, 7
	h.s.offerings[10] = pm
	got, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(false)}, "provider fixed")
	if err != nil || got.PausedAt != nil || got.MissedSyncs != 0 {
		t.Fatalf("resume = %+v, %v", got, err)
	}
	if h.s.offerings[10].MissedSyncs != 0 || h.s.offerings[10].PausedAt != nil {
		t.Fatalf("stored offering = %+v", h.s.offerings[10])
	}
}

// priceChanged maps discovered row 60 to offering 10 and gives the offering a
// synced cost, a manual cost over it and then a newer synced cost, so the row
// is in the "price changed" view. It returns the manual and newer synced
// versions.
func (h *harness) priceChanged(t *testing.T) (manual, synced domainmodel.CostVersion) {
	t.Helper()
	h.s.discovered[60] = domainmodel.DiscoveredModel{ID: 60, ProviderID: 70, UpstreamModelID: "m", ProviderModelID: uptr(10)}
	p := priceRepo{h.s}
	add := func(src domainmodel.CostSource, amount domainmodel.MicroUSD) domainmodel.CostVersion {
		v, err := p.AppendCost(ctx(), domainmodel.CostVersion{ProviderModelID: 10, Price: prompt(amount), Source: src})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	add(domainmodel.CostSourceSynced, 100)
	manual = add(domainmodel.CostSourceManual, 120)
	synced = add(domainmodel.CostSourceSynced, 150)
	return manual, synced
}

func (h *harness) openCost(id uint, src domainmodel.CostSource) *domainmodel.CostVersion {
	for i := range h.s.costs {
		c := h.s.costs[i]
		if c.ProviderModelID == id && c.Source == src && c.SupersededAt == nil {
			return &c
		}
	}
	return nil
}

// requireLockedReread checks that DecideCost locked the offering's model and
// re-read the row in the transaction after taking the lock.
func (h *harness) requireLockedReread(t *testing.T) {
	t.Helper()
	if h.s.locks[h.modelID] != 1 {
		t.Fatalf("model locks = %d; want 1", h.s.locks[h.modelID])
	}
	for _, r := range h.s.viewReads {
		if r.inTx && r.locks > 0 {
			return
		}
	}
	t.Fatalf("no re-read under the lock: %+v", h.s.viewReads)
}

func TestDecideCostKeepLocksAndAcknowledges(t *testing.T) {
	h := newHarness(t)
	manual, synced := h.priceChanged(t)

	d, err := h.svc.DecideCost(ctx(), "5", 60, false, SeenCosts{}, "keep our price")
	if err != nil {
		t.Fatal(err)
	}
	if d.AcknowledgedCostVersionID == nil || *d.AcknowledgedCostVersionID != synced.ID {
		t.Fatalf("acknowledged %v; want %d", d.AcknowledgedCostVersionID, synced.ID)
	}
	if m := h.openCost(10, domainmodel.CostSourceManual); m == nil || m.ID != manual.ID {
		t.Fatalf("open manual cost = %+v; want %d kept", m, manual.ID)
	}
	h.requireLockedReread(t)
	if !slices.Contains(*h.events, "audit:"+ActionCostDecision) {
		t.Fatalf("events = %v; want the decision audited", *h.events)
	}
}

func TestDecideCostAcceptClosesManualUnderTheLock(t *testing.T) {
	h := newHarness(t)
	h.cutover = true
	_, synced := h.priceChanged(t)

	d, err := h.svc.DecideCost(ctx(), "5", 60, true, SeenCosts{}, "take the new price")
	if err != nil {
		t.Fatal(err)
	}
	if d.AcknowledgedCostVersionID == nil || *d.AcknowledgedCostVersionID != synced.ID {
		t.Fatalf("acknowledged %v; want %d", d.AcknowledgedCostVersionID, synced.ID)
	}
	if m := h.openCost(10, domainmodel.CostSourceManual); m != nil {
		t.Fatalf("manual cost %d still open", m.ID)
	}
	h.requireLockedReread(t)
}

func TestDecideCostAcceptRefusedBeforeCutover(t *testing.T) {
	h := newHarness(t)
	manual, _ := h.priceChanged(t)

	_, err := h.svc.DecideCost(ctx(), "5", 60, true, SeenCosts{}, "take the new price")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if m := h.openCost(10, domainmodel.CostSourceManual); m == nil || m.ID != manual.ID {
		t.Fatalf("open manual cost = %+v; want %d kept", m, manual.ID)
	}
	if h.s.locks[h.modelID] != 0 || h.s.discovered[60].AcknowledgedCostVersionID != nil {
		t.Fatalf("a refused accept wrote: locks=%d ack=%v", h.s.locks[h.modelID], h.s.discovered[60].AcknowledgedCostVersionID)
	}
}

// A write that lands between the read and the decision makes the decision
// stale: nothing is closed or acknowledged and the caller gets a 409.
func TestDecideCostRefusesWhenPricesChangedSinceTheRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		accept bool
		write  func(s *store)
	}{
		{"newer synced cost, keep", false, func(s *store) { appendCost(s, domainmodel.CostSourceSynced, 170) }},
		{"newer synced cost, accept", true, func(s *store) { appendCost(s, domainmodel.CostSourceSynced, 170) }},
		{"new manual cost, keep", false, func(s *store) { appendCost(s, domainmodel.CostSourceManual, 130) }},
		{"manual cost closed, accept", true, func(s *store) {
			if err := (priceRepo{s}).CloseCost(ctx(), 10, domainmodel.CostSourceManual, nil, "reverted"); err != nil {
				panic(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cutover = true
			h.priceChanged(t)
			h.s.afterViewRead = tc.write
			before := append([]domainmodel.CostVersion{}, h.s.costs...)

			_, err := h.svc.DecideCost(ctx(), "5", 60, tc.accept, SeenCosts{}, "decide")
			requireType(t, err, platformerrors.ErrorTypeConflict)
			if !strings.Contains(err.Error(), "reload") {
				t.Fatalf("error %q; want it to say reload", err)
			}
			if h.s.discovered[60].AcknowledgedCostVersionID != nil {
				t.Fatalf("a stale decision acknowledged %d", *h.s.discovered[60].AcknowledgedCostVersionID)
			}
			if len(h.s.costs) != len(before)+1 && tc.name != "manual cost closed, accept" {
				t.Fatalf("costs = %d; want only the concurrent write on top of %d", len(h.s.costs), len(before))
			}
			if slices.Contains(*h.events, "audit:"+ActionCostDecision) || !slices.Contains(*h.events, "rollback") {
				t.Fatalf("events = %v; want a rollback and no audit", *h.events)
			}
		})
	}
}

// An offering with no model is locked by its model key, as inbox sync locks
// it, after the row locks of the models serving that key (here the harness
// model's other offerings carry acme/m), taken first in ascending id
// (domainmodel.LockKeyModels), so it serializes with writes to those models
// that change the key's routing.
func TestDecideCostLocksAModelLessOfferingByItsModelKey(t *testing.T) {
	h := newHarness(t)
	h.priceChanged(t)
	pm := h.s.offerings[10]
	pm.ModelCatalogID = nil
	h.s.offerings[10] = pm

	if _, err := h.svc.DecideCost(ctx(), "5", 60, false, SeenCosts{}, "keep our price"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.s.keyLocks, []string{"acme/m"}) {
		t.Fatalf("model-key locks = %v; want [acme/m]", h.s.keyLocks)
	}
	if h.s.locks[h.modelID] != 1 {
		t.Fatalf("model locks = %d; want the lock of the model serving acme/m", h.s.locks[h.modelID])
	}
}

func appendCost(s *store, src domainmodel.CostSource, amount domainmodel.MicroUSD) {
	if _, err := (priceRepo{s}).AppendCost(ctx(), domainmodel.CostVersion{ProviderModelID: 10, Price: prompt(amount), Source: src}); err != nil {
		panic(err)
	}
}

// The versions the admin saw bind the decision: a stale seen synced or
// effective id is a 409 that writes nothing; matching ids decide.
func TestDecideCostChecksTheSeenVersions(t *testing.T) {
	for _, tc := range []struct {
		name string
		seen func(manual, synced domainmodel.CostVersion) SeenCosts
	}{
		{"older synced cost", func(_, synced domainmodel.CostVersion) SeenCosts {
			return SeenCosts{SyncedCostID: uptr(synced.ID - 2)}
		}},
		{"other effective cost", func(manual, synced domainmodel.CostVersion) SeenCosts {
			return SeenCosts{SyncedCostID: uptr(synced.ID), EffectiveCostID: uptr(manual.ID + 100)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			manual, synced := h.priceChanged(t)
			_, err := h.svc.DecideCost(ctx(), "5", 60, false, tc.seen(manual, synced), "keep")
			requireType(t, err, platformerrors.ErrorTypeConflict)
			if !strings.Contains(err.Error(), "since you looked") {
				t.Fatalf("error %q", err)
			}
			if h.s.discovered[60].AcknowledgedCostVersionID != nil {
				t.Fatal("a stale decision acknowledged a version")
			}
		})
	}

	h := newHarness(t)
	manual, synced := h.priceChanged(t)
	d, err := h.svc.DecideCost(ctx(), "5", 60, false, SeenCosts{SyncedCostID: uptr(synced.ID), EffectiveCostID: uptr(manual.ID)}, "keep")
	if err != nil || d.AcknowledgedCostVersionID == nil || *d.AcknowledgedCostVersionID != synced.ID {
		t.Fatalf("matching seen ids = %+v, %v", d, err)
	}
}

// An offering with only a legacy cost shows each new synced cost as a price
// change against the legacy one until it is acknowledged.
func TestPriceChangedShowsSyncedCostsOverALegacyCost(t *testing.T) {
	h := newHarness(t)
	h.s.discovered[60] = domainmodel.DiscoveredModel{ID: 60, ProviderID: 70, UpstreamModelID: "m", ProviderModelID: uptr(10)}
	p := priceRepo{h.s}
	legacy, _ := p.AppendCost(ctx(), domainmodel.CostVersion{ProviderModelID: 10, Price: prompt(100), Source: domainmodel.CostSourceLegacy})
	synced, _ := p.AppendCost(ctx(), domainmodel.CostVersion{ProviderModelID: 10, Price: prompt(150), Source: domainmodel.CostSourceSynced})
	view := func() []domainmodel.InboxRow {
		rows, err := reposOf(h.s).Discovery.ListView(ctx(), domainmodel.InboxViewPriceChanged, nil)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows := view()
	if len(rows) != 1 || rows[0].EffectiveCost == nil || rows[0].EffectiveCost.ID != legacy.ID || rows[0].NewestSyncedCost.ID != synced.ID {
		t.Fatalf("rows = %+v; want the legacy cost as effective and the synced one as newest", rows)
	}
	if _, err := h.svc.DecideCost(ctx(), "5", 60, false, SeenCosts{SyncedCostID: uptr(synced.ID), EffectiveCostID: uptr(legacy.ID)}, "keep"); err != nil {
		t.Fatal(err)
	}
	if rows := view(); len(rows) != 0 {
		t.Fatalf("after acknowledgement rows = %+v", rows)
	}
	_, _ = p.AppendCost(ctx(), domainmodel.CostVersion{ProviderModelID: 10, Price: prompt(170), Source: domainmodel.CostSourceSynced})
	if rows := view(); len(rows) != 1 {
		t.Fatalf("a newer synced cost: rows = %+v", rows)
	}
}

// A sell edit mirrors only the offerings it affects: an override its own
// offering, a default the inheriting offerings that already have a legacy
// price. A legacy-unpriced offering is priced only by an edit naming it.
func TestSellEditMirrorsOnlyTheOfferingsItAffects(t *testing.T) {
	h := newHarness(t)
	unpriced := h.s.offerings[11]
	unpriced.Pricing = domainmodel.Pricing{}
	h.s.offerings[11] = unpriced

	// A default edit skips the legacy-unpriced inheritor.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	if got := h.s.offerings[11]; len(got.Pricing.Lines) != 0 || got.PricingSource != domainmodel.PricingSourceSynced {
		t.Fatalf("a default edit priced the legacy-unpriced offering: %+v (%s)", got.Pricing, got.PricingSource)
	}
	if h.openLegacy(11) != nil {
		t.Fatal("a default edit gave the legacy-unpriced offering a legacy cost")
	}
	for _, id := range []uint{10, 12} {
		if got := h.s.offerings[id].Pricing; len(got.Lines) != 2 || got.Lines[0].Amount != 100 {
			t.Fatalf("inheriting offering %d mirrors %+v; want 100", id, got)
		}
	}

	// An override of offering 10 writes 10 only, even where 12's legacy price
	// has drifted from the default it inherits.
	drifted := h.s.offerings[12]
	drifted.Pricing = prompt(5)
	h.s.offerings[12] = drifted
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), prompt(300), "premium"); err != nil {
		t.Fatal(err)
	}
	if h.s.offerings[10].Pricing.Lines[0].Amount != 300 {
		t.Fatal("the overridden offering was not mirrored")
	}
	if h.s.offerings[12].Pricing.Lines[0].Amount != 5 || len(h.s.offerings[11].Pricing.Lines) != 0 {
		t.Fatalf("an override of 10 wrote other offerings: 11=%+v 12=%+v", h.s.offerings[11].Pricing, h.s.offerings[12].Pricing)
	}

	// Closing 10's override mirrors 10 only.
	if _, err := h.svc.CloseSellOverride(ctx(), "5", 10, "back"); err != nil {
		t.Fatal(err)
	}
	if h.s.offerings[10].Pricing.Lines[0].Amount != 100 || h.s.offerings[12].Pricing.Lines[0].Amount != 5 ||
		len(h.s.offerings[11].Pricing.Lines) != 0 {
		t.Fatalf("closing 10's override: 10=%+v 11=%+v 12=%+v", h.s.offerings[10].Pricing, h.s.offerings[11].Pricing, h.s.offerings[12].Pricing)
	}

	// An override naming the legacy-unpriced offering prices it.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(200), "price 11"); err != nil {
		t.Fatal(err)
	}
	if got := h.s.offerings[11]; len(got.Pricing.Lines) != 2 || got.Pricing.Lines[0].Amount != 200 || got.PricingSource != domainmodel.PricingSourceManual {
		t.Fatalf("an override of 11 mirrors %+v (%s); want 200, manual", got.Pricing, got.PricingSource)
	}
}

// UpdateOffering writes only the columns it changes: a price native sync
// commits after the admin read survives an activation and a token-limit edit.
func TestUpdateOfferingNeverWritesBackAStalePrice(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "launch"); err != nil {
		t.Fatal(err)
	}
	synced := prompt(42)
	// lockOffering reads the offering, locks, and reads it again; the price
	// lands after that second read, just before the write.
	raceOn := func(id uint) func(*store, int) {
		return func(s *store, n int) {
			if n != 2 {
				return
			}
			pm := s.offerings[id]
			pm.Pricing, pm.PricingSource = synced, domainmodel.PricingSourceSynced
			s.offerings[id] = pm
		}
	}
	limits := domainmodel.TokenLimits{ContextLength: 2000, MaxCompletionTokens: 200}
	h.s.afterOfferingRead, h.s.offeringReads = raceOn(12), 0
	returned, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{TokenLimits: &limits}, "limits")
	if err != nil {
		t.Fatal(err)
	}
	if domainmodel.PricingHash(returned.Pricing.Lines) != domainmodel.PricingHash(synced.Lines) {
		t.Fatalf("the response carries the stale price %+v", returned.Pricing)
	}
	got := h.s.offerings[12]
	if got.TokenLimits == nil || got.TokenLimits.ContextLength != 2000 {
		t.Fatalf("token limits not written: %+v", got.TokenLimits)
	}
	if domainmodel.PricingHash(got.Pricing.Lines) != domainmodel.PricingHash(synced.Lines) || got.PricingSource != domainmodel.PricingSourceSynced {
		t.Fatalf("a token-limit edit wrote back the stale price: %+v (%s)", got.Pricing, got.PricingSource)
	}

	// Deactivating 10 (11 stays a priced replacement) leaves the price too.
	h.s.afterOfferingRead, h.s.offeringReads = raceOn(10), 0
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Active: ptrBool(false)}, "off"); err != nil {
		t.Fatal(err)
	}
	got = h.s.offerings[10]
	if got.Active || domainmodel.PricingHash(got.Pricing.Lines) != domainmodel.PricingHash(synced.Lines) {
		t.Fatalf("deactivation: active=%v price=%+v; want inactive with the synced price", got.Active, got.Pricing)
	}
}

// A replacement must be billable at the price admission charges it: an
// eligible same-key sibling with no legacy price is admitted at the
// model-wide rate of the key (domainmodel.ModelKeyRate), the maximum over
// the key's active rows. Deactivating the only priced offering takes its
// price out of that rate and is refused; pausing it leaves the row active,
// its price still in the rate, and is allowed.
func TestLastEligibleNeedsABillableReplacement(t *testing.T) {
	h := newHarness(t)
	unpriced := h.s.offerings[11]
	unpriced.Pricing = domainmodel.Pricing{}
	h.s.offerings[11] = unpriced

	_, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Active: ptrBool(false)}, "off")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !h.s.offerings[10].Active || h.s.offerings[10].PausedAt != nil {
		t.Fatal("a refused change still changed offering 10")
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pause with the paused row's price still in the model-wide rate: %v", err)
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
		t.Fatal(err)
	}
	// The unpriced offering itself can go: 10 still serves the key billably.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatal(err)
	}
}

// A sibling priced per request only is no replacement for a text model:
// text admission requires a completion-token rate.
func TestLastEligibleNeedsEveryRequiredUnitPriced(t *testing.T) {
	h := newHarness(t)
	partial := h.s.offerings[11]
	partial.Pricing = domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.PerRequest, Amount: 1000, Currency: "USD"}}}
	h.s.offerings[11] = partial
	_, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
}

// A draft whose first offering was mapped active before the model had a
// default has no legacy price: the default does not write one (it targets
// the model), so go-live refuses until an override, equal to the default
// as a seed writes it, prices that offering.
func TestGoLiveNeedsAnOfferingAdmissionCanPrice(t *testing.T) {
	h := newHarness(t)
	id := "acme/fresh"
	m, err := h.svc.CreateModel(ctx(), "5", CreateModelInput{ModelAttributes: ModelAttributes{PublicID: &id}, Reason: "new"})
	if err != nil {
		t.Fatal(err)
	}
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	h.s.discovered[60] = domainmodel.DiscoveredModel{ID: 60, ProviderID: 99, UpstreamModelID: "fresh", Raw: json.RawMessage(`{"id":"fresh"}`)}
	pm, err := h.svc.MapDiscovered(ctx(), "5", m.ID, 60, true, "map")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AppendSellPrice(ctx(), "5", m.ID, nil, prompt(100), "default"); err != nil {
		t.Fatal(err)
	}
	if got := h.s.offerings[pm.ID].Pricing; len(got.Lines) != 0 {
		t.Fatalf("the default priced the legacy-unpriced offering: %+v", got)
	}
	_, _, err = h.svc.ChangeLifecycle(ctx(), "5", m.ID, domainmodel.LifecycleLive, "launch")
	var gl *GoLiveError
	if !errorsAs(err, &gl) || !strings.Contains(strings.Join(gl.Blocks, "\n"), "billing price") {
		t.Fatalf("go-live with no billing price = %v; want a billing price block", err)
	}

	// An override on the offering, at the default's price, prices it.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", m.ID, &pm.ID, prompt(100), "seed"); err != nil {
		t.Fatal(err)
	}
	if got := h.s.offerings[pm.ID]; len(got.Pricing.Lines) != 2 || got.Pricing.Lines[0].Amount != 100 || got.PricingSource != domainmodel.PricingSourceManual {
		t.Fatalf("override mirrored %+v (%s); want 100, manual", got.Pricing, got.PricingSource)
	}
	if _, warnings, err := h.svc.ChangeLifecycle(ctx(), "5", m.ID, domainmodel.LifecycleLive, "launch"); err != nil || len(warnings) != 0 {
		t.Fatalf("go-live = %v, %v", warnings, err)
	}
}

// A PATCH that clears an attribute writes the clear: an empty feature flag
// or family and a false capability reach the store, and the attributes not
// sent are kept.
func TestUpdateModelPersistsClears(t *testing.T) {
	h := newHarness(t)
	m := h.s.models[1]
	flag, desc := "beta", "kept"
	m.RequiresFeatureFlag, m.Family, m.SupportsImages, m.Description = &flag, "acme", true, &desc
	h.s.models[1] = m

	empty, off := "", false
	got, err := h.svc.UpdateModel(ctx(), "5", 1, ModelAttributes{RequiresFeatureFlag: &empty, Family: &empty, SupportsImages: &off, DisplayName: &empty}, "clear")
	if err != nil {
		t.Fatal(err)
	}
	stored := h.s.models[1]
	if stored.RequiresFeatureFlag != nil || stored.Family != "" || stored.SupportsImages {
		t.Fatalf("stored %+v; want the flag, family and images cleared", stored)
	}
	if got.RequiresFeatureFlag != nil || got.Family != "" {
		t.Fatalf("response %+v disagrees with the store", got)
	}
	if stored.Description == nil || *stored.Description != "kept" || stored.ModelDisplayName != "M" {
		t.Fatalf("unsent attributes changed: %+v", stored)
	}
}

// A public id that is already an offering's model key on another model (or
// on none) is refused for create, rename, map and go-live.
func TestPublicIDThatRoutesToAnotherModelIsReserved(t *testing.T) {
	h := newHarness(t)
	other := uint(2)
	h.s.models[2] = domainmodel.ModelCatalog{ID: 2, PublicID: "acme/canonical", Lifecycle: domainmodel.LifecycleLive}
	h.s.offerings[20] = domainmodel.ProviderModel{ID: 20, ProviderID: 70, ModelCatalogID: &other, ModelPublicID: "upstream-key",
		ProviderOriginalModelID: "upstream-key", Active: true, Pricing: prompt(1)}
	h.s.offerings[21] = domainmodel.ProviderModel{ID: 21, ProviderID: 71, ModelPublicID: "orphan-key",
		ProviderOriginalModelID: "orphan-key", Active: true, Pricing: prompt(1)}

	for _, taken := range []string{"upstream-key", "orphan-key"} {
		taken := taken
		_, err := h.svc.CreateModel(ctx(), "5", CreateModelInput{ModelAttributes: ModelAttributes{PublicID: &taken}, Reason: "dup"})
		requireType(t, err, platformerrors.ErrorTypeConflict)
		if !strings.Contains(err.Error(), "routes to an offering of another model") {
			t.Fatalf("create %q: %v", taken, err)
		}
	}

	id := "acme/draft"
	m, err := h.svc.CreateModel(ctx(), "5", CreateModelInput{ModelAttributes: ModelAttributes{PublicID: &id}, DefaultPrice: ptrPrice(prompt(10)), Reason: "new"})
	if err != nil {
		t.Fatal(err)
	}
	taken := "upstream-key"
	_, err = h.svc.UpdateModel(ctx(), "5", m.ID, ModelAttributes{PublicID: &taken}, "rename")
	requireType(t, err, platformerrors.ErrorTypeConflict)

	// Legacy sync keys an unrelated offering by the draft's public id after
	// the draft was created: mapping and go-live refuse.
	h.s.offerings[22] = domainmodel.ProviderModel{ID: 22, ProviderID: 72, ModelCatalogID: &other, ModelPublicID: id,
		ProviderOriginalModelID: id, Active: true, Pricing: prompt(1)}
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	h.s.discovered[61] = domainmodel.DiscoveredModel{ID: 61, ProviderID: 99, UpstreamModelID: "d", Raw: json.RawMessage(`{"id":"d"}`)}
	_, err = h.svc.MapDiscovered(ctx(), "5", m.ID, 61, true, "map")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, _, err = h.svc.ChangeLifecycle(ctx(), "5", m.ID, domainmodel.LifecycleLive, "launch")
	var gl *GoLiveError
	if !errorsAs(err, &gl) || !strings.Contains(strings.Join(gl.Blocks, "\n"), "routes to an offering of another model") {
		t.Fatalf("go-live = %v; want a routing block", err)
	}
}

// A sell price write that would leave a live model's key with no eligible
// offering pricing every unit admission requires is refused and rolled back,
// override or default; one that keeps such an offering is accepted.
func TestSellPriceWriteKeepsTheLastBillableOffering(t *testing.T) {
	promptOnly := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"}}}

	h := newHarness(t)
	// 11 is paused: 10 is the key's only eligible, billable offering.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatal(err)
	}
	before := h.s.offerings[10].Pricing
	_, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), promptOnly, "drop completion")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.AppendSellPrice(ctx(), "5", 1, nil, promptOnly, "drop completion")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if got := h.s.offerings[10].Pricing; domainmodel.PricingHash(got.Lines) != domainmodel.PricingHash(before.Lines) {
		t.Fatalf("a refused write still mirrored %+v", got)
	}
	if open, _ := openSellVersionID(ctx(), reposOf(h.s), 1, uptr(10)); open != 0 {
		t.Fatal("a refused override write left a sell version open")
	}
	// A complete price is accepted.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), prompt(7), "reprice"); err != nil {
		t.Fatal(err)
	}

	// With 11 eligible and billable, 10 may lose a unit.
	h = newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), promptOnly, "drop completion"); err != nil {
		t.Fatal(err)
	}
}

// Legacy routing selects one offering per key, the lowest priced line
// (routingcost.LegacySelect), and admission refuses a request on it unless it
// is billable, whatever its siblings price. A sell price write or override
// close that makes the selected offering unbillable is refused even though
// a billable sibling remains.
func TestSellPriceWriteKeepsTheRoutedOfferingBillable(t *testing.T) {
	promptOnly := func(amount domainmodel.MicroUSD) domainmodel.Pricing {
		return domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"}}}
	}

	// The cheaper offering 10 loses its completion rate at a lower prompt
	// rate: it stays selected, 11 is a complete but unused backup.
	h := newHarness(t)
	h.s.setPricing(11, prompt(10))
	_, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), promptOnly(1), "cheaper, prompt only")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 10") {
		t.Fatalf("refusal %v; want it to name the routed offering", err)
	}

	// A sibling made cheaper but unbillable takes the selection.
	h = newHarness(t)
	h.s.setPricing(10, prompt(10))
	_, err = h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), promptOnly(5), "cheaper, prompt only")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if got := h.s.offerings[11].Pricing; domainmodel.PricingHash(got.Lines) != domainmodel.PricingHash(prompt(1).Lines) {
		t.Fatalf("a refused write still mirrored %+v", got)
	}
	// Priced above the billable offering it is not selected: accepted.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), promptOnly(50), "dearer, prompt only"); err != nil {
		t.Fatal(err)
	}

	// Closing an override makes 10 inherit a prompt-only default that ties
	// with 11, and the tie goes to the lower id, 10.
	h = newHarness(t)
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(10), prompt(1), "complete"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, promptOnly(3), "default"); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.CloseSellOverride(ctx(), "5", 10, "inherit")
	requireType(t, err, platformerrors.ErrorTypeConflict)
}

// Pausing or deactivating an offering is refused when routing would then
// select an unbillable sibling for the key, even though a billable one is
// still eligible.
func TestPauseKeepsTheRoutedOfferingBillable(t *testing.T) {
	h := newHarness(t)
	h.s.setPricing(11, domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"}}})
	twelve := h.s.offerings[12]
	twelve.Active, twelve.Pricing = true, prompt(9)
	h.s.offerings[12] = twelve

	// 10 (1) is selected; without it 11 (5) would be, ahead of 12 (9).
	_, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Active: ptrBool(false)}, "off")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !h.s.offerings[10].Active || h.s.offerings[10].PausedAt != nil {
		t.Fatal("a refused change still changed offering 10")
	}
	// Pausing the unbillable 11 leaves 10 selected; then 10 may go to 12.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatal(err)
	}
}

// setPricing sets an offering's legacy price, the price routing ranks it by.
func (s *store) setPricing(id uint, p domainmodel.Pricing) {
	pm := s.offerings[id]
	pm.Pricing = p
	s.offerings[id] = pm
}

func promptOnly(amount domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"}}}
}

// Resuming a paused offering that is cheaper but priced for prompts only
// would make it what routing selects for the key, and admission refuses its
// text requests without trying the complete siblings: refused with 409,
// nothing written. On a key with no billable offering before, the resume is
// allowed.
func TestResumeKeepsTheRoutedOfferingBillable(t *testing.T) {
	h := newHarness(t)
	h.s.setPricing(10, prompt(3))
	h.s.setPricing(11, prompt(5))
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	twelve := h.s.offerings[12]
	twelve.Active, twelve.Pricing, twelve.PausedAt, twelve.PausedReason = true, promptOnly(1), &at, domainmodel.PausedReasonAdmin
	h.s.offerings[12] = twelve

	_, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), `resuming this offering would route "acme/m" on the live model to offering 12`) {
		t.Fatalf("refusal %v; want it to name the resume and offering 12", err)
	}
	if h.s.offerings[12].PausedAt == nil {
		t.Fatal("a refused resume still resumed offering 12")
	}

	// Priced above the complete offerings it is not selected: allowed.
	h.s.setPricing(12, promptOnly(9))
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
		t.Fatal(err)
	}

	// No billable offering served the key before: the resume goes through.
	h = newHarness(t)
	h.s.setPricing(10, promptOnly(3))
	h.s.setPricing(11, promptOnly(5))
	twelve = h.s.offerings[12]
	twelve.Active, twelve.Pricing, twelve.PausedAt, twelve.PausedReason = true, promptOnly(1), &at, domainmodel.PausedReasonAdmin
	h.s.offerings[12] = twelve
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
		t.Fatalf("resume on an already unbillable key: %v", err)
	}
}

// Activating an offering whose override is cheaper but prompt-only is
// refused the same way, after the activation's mirror.
func TestActivateKeepsTheRoutedOfferingBillable(t *testing.T) {
	h := newHarness(t)
	h.s.setPricing(10, prompt(3))
	h.s.setPricing(11, prompt(5))
	// 12 is inactive, so its override changes no routing.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(12), promptOnly(1), "cheap"); err != nil {
		t.Fatal(err)
	}
	_, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Active: ptrBool(true)}, "enable")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "activating this offering would route") || !strings.Contains(err.Error(), "offering 12") {
		t.Fatalf("refusal %v; want it to name the activation and offering 12", err)
	}
	if h.s.offerings[12].Active {
		t.Fatal("a refused activation was kept")
	}

	// No billable offering served the key before: allowed.
	h = newHarness(t)
	h.s.setPricing(10, promptOnly(3))
	h.s.setPricing(11, promptOnly(5))
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(12), promptOnly(1), "cheap"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Active: ptrBool(true)}, "enable"); err != nil {
		t.Fatalf("activation on an already unbillable key: %v", err)
	}
}

// Mapping a discovered row as an active offering that inherits a cheaper,
// prompt-only default is refused: no offering is created and the row stays
// unmapped. Mapped inactive it serves nothing and is allowed.
func TestMapAsActiveKeepsTheRoutedOfferingBillable(t *testing.T) {
	h := newHarness(t)
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	for id, p := range map[uint]domainmodel.Pricing{10: prompt(3), 11: prompt(5)} {
		if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(id), p, "complete"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, promptOnly(1), "default"); err != nil {
		t.Fatal(err)
	}
	h.s.discovered[50] = domainmodel.DiscoveredModel{ID: 50, ProviderID: 99, UpstreamModelID: "m-cheap"}
	offerings := len(h.s.offerings)

	_, err := h.svc.MapDiscovered(ctx(), "5", 1, 50, true, "add")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "mapping this offering as active would route") {
		t.Fatalf("refusal %v; want it to name the map", err)
	}
	if len(h.s.offerings) != offerings || h.s.discovered[50].ProviderModelID != nil {
		t.Fatal("a refused map left an offering or a mapping behind")
	}
	if _, err := h.svc.MapDiscovered(ctx(), "5", 1, 50, false, "add"); err != nil {
		t.Fatalf("map as inactive: %v", err)
	}
}

// The upstream id selects the dialect an offering is billed for, so
// remapping the selected offering to a transcription model leaves it with
// no rate its requests need: refused, the old upstream id kept.
func TestRemapKeepsTheRoutedOfferingBillable(t *testing.T) {
	h := newHarness(t)
	h.s.setPricing(11, prompt(5))
	h.s.discovered[51] = domainmodel.DiscoveredModel{ID: 51, ProviderID: 70, UpstreamModelID: "whisper-1"}
	_, err := h.svc.RemapDiscovered(ctx(), "5", 1, 51, 10, "renamed")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "remapping this offering would route") {
		t.Fatalf("refusal %v; want it to name the remap", err)
	}
	if got := h.s.offerings[10].ProviderOriginalModelID; got != "m" || h.s.discovered[51].ProviderModelID != nil {
		t.Fatalf("a refused remap still changed the offering (%q) or the row", got)
	}
}

// routedUnbillable sets acme/m so that routing already selects an
// unbillable offering although a billable one is eligible: 10 (prompt-only,
// 3) is selected ahead of 11 (complete, 5).
func routedUnbillable(h *harness) {
	h.s.setPricing(10, promptOnly(3))
	h.s.setPricing(11, prompt(5))
}

// whileNotServed runs fn with the model a draft and inactive: its offerings
// are then no routing candidates, so the key has no billable route for the
// routed-offering guard to keep and the setup's own writes pass.
func whileNotServed(t *testing.T, h *harness, fn func()) {
	t.Helper()
	m := h.s.models[1]
	draft, off := m, false
	draft.Lifecycle, draft.Active = domainmodel.LifecycleDraft, &off
	h.s.models[1] = draft
	fn()
	h.s.models[1] = m
}

// A write on a key whose routed offering was already unbillable leaves its
// routing no worse, so the guard lets it through even when a sibling is
// billable and the write keeps an unbillable offering selected: resume,
// activation, map as active, remap and pause.
func TestRoutedGuardAllowsWritesOnAKeyAlreadyRoutedUnbillable(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	// Resume of a cheaper prompt-only offering.
	h := newHarness(t)
	routedUnbillable(h)
	twelve := h.s.offerings[12]
	twelve.Active, twelve.Pricing, twelve.PausedAt, twelve.PausedReason = true, promptOnly(1), &at, domainmodel.PausedReasonAdmin
	h.s.offerings[12] = twelve
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
		t.Fatalf("resume: %v", err)
	}

	// Activation of an offering with a cheaper prompt-only override.
	h = newHarness(t)
	whileNotServed(t, h, func() {
		for id, p := range map[uint]domainmodel.Pricing{10: promptOnly(3), 11: prompt(5), 12: promptOnly(1)} {
			if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(id), p, "setup"); err != nil {
				t.Fatal(err)
			}
		}
	})
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Active: ptrBool(true)}, "enable"); err != nil {
		t.Fatalf("activation: %v", err)
	}

	// Map as active of a row inheriting a cheaper prompt-only default.
	h = newHarness(t)
	h.svc.providers.(fakeProviders)[99] = &domainmodel.Provider{ID: 99, Active: true, Kind: domainmodel.ProviderCustom}
	whileNotServed(t, h, func() {
		for id, p := range map[uint]domainmodel.Pricing{10: promptOnly(3), 11: prompt(5)} {
			if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(id), p, "setup"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, promptOnly(1), "default"); err != nil {
			t.Fatal(err)
		}
	})
	h.s.discovered[50] = domainmodel.DiscoveredModel{ID: 50, ProviderID: 99, UpstreamModelID: "m-cheap"}
	if _, err := h.svc.MapDiscovered(ctx(), "5", 1, 50, true, "add"); err != nil {
		t.Fatalf("map as active: %v", err)
	}

	// Remap of the selected, already unbillable offering.
	h = newHarness(t)
	routedUnbillable(h)
	h.s.discovered[51] = domainmodel.DiscoveredModel{ID: 51, ProviderID: 70, UpstreamModelID: "whisper-1"}
	if _, err := h.svc.RemapDiscovered(ctx(), "5", 1, 51, 10, "renamed"); err != nil {
		t.Fatalf("remap: %v", err)
	}

	// Pause of the selected offering when the next one is unbillable too.
	h = newHarness(t)
	h.s.setPricing(10, promptOnly(3))
	h.s.setPricing(11, promptOnly(5))
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pause: %v", err)
	}
}

// lockedProviders answers the locked read (ActiveForShare) from locked, which
// can differ from what GetByIDs, an unlocked read, returns: a provider
// disabled by a commit the unlocked read missed. It records whether each
// locked read ran in the transaction.
type lockedProviders struct {
	fakeProviders
	s      *store
	locked map[uint]bool
	inTx   []bool
}

func (p *lockedProviders) ActiveForShare(_ context.Context, ids []uint) (map[uint]bool, error) {
	p.inTx = append(p.inTx, p.s.inTx)
	out := map[uint]bool{}
	for _, id := range ids {
		out[id] = p.locked[id]
	}
	return out, nil
}

// The guard reads its providers' state with the locked read, inside the
// transaction: with provider 71 disabled there, pausing 10 would leave
// acme/m with no eligible offering (12 is inactive) and is refused, although
// the unlocked read still shows 71 active.
func TestRoutedGuardReadsProviderStateLocked(t *testing.T) {
	h := newHarness(t)
	providers := &lockedProviders{fakeProviders: h.svc.providers.(fakeProviders), s: h.s, locked: map[uint]bool{70: true, 71: false, 72: true}}
	h.svc.providers = providers
	_, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if h.s.offerings[10].PausedAt != nil {
		t.Fatal("a refused pause still paused offering 10")
	}
	if len(providers.inTx) == 0 || slices.Contains(providers.inTx, false) {
		t.Fatalf("locked provider reads in a transaction: %v; want every one", providers.inTx)
	}
}

// The guard checks only the keys a write affects: a resume or a price
// override of an offering under acme/other is not refused because acme/m,
// a key of the same model the write does not touch, is routed to an
// unbillable offering while a sibling is billable.
func TestRoutedGuardChecksOnlyTheKeysTheWriteAffects(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := newHarness(t)
	routedUnbillable(h)
	twelve := h.s.offerings[12]
	twelve.ModelPublicID, twelve.Active, twelve.Pricing = "acme/other", true, prompt(1)
	twelve.PausedAt, twelve.PausedReason = &at, domainmodel.PausedReasonAdmin
	h.s.offerings[12] = twelve
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
		t.Fatalf("resume under acme/other: %v", err)
	}
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(12), prompt(2), "reprice"); err != nil {
		t.Fatalf("override under acme/other: %v", err)
	}
	// The affected key is still checked: pricing 12 prompt-only, so the
	// selected offering of acme/other becomes unbillable, is refused.
	_, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(12), promptOnly(2), "reprice")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), `"acme/other"`) {
		t.Fatalf("refusal %v; want it to name acme/other", err)
	}
}

// commitBetweenReads runs commit once, on the guard's first locked provider
// read: readRouting has already read the before snapshot's offerings, so the
// commit is seen only by the after snapshot. It stands for a write committed
// meanwhile on an offering the guarded write does not touch.
type commitBetweenReads struct {
	fakeProviders
	reads  int
	commit func()
}

func (p *commitBetweenReads) ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error) {
	p.reads++
	if p.reads == 1 {
		p.commit()
	}
	return p.fakeProviders.ActiveForShare(ctx, ids)
}

// A key the write does not affect is not checked even when its routed
// offering was billable before and is unbillable after, changed by a commit
// in between: a resume (explicit keys) and an override price (the keys the
// mirror repriced) of offering 12 under acme/other succeed while acme/m
// goes prompt-only.
func TestRoutedGuardIgnoresAnUnaffectedKeyChangedMeanwhile(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	setup := func(t *testing.T, paused bool) *harness {
		h := newHarness(t)
		twelve := h.s.offerings[12]
		twelve.ModelPublicID, twelve.Active, twelve.Pricing = "acme/other", true, prompt(1)
		if paused {
			twelve.PausedAt, twelve.PausedReason = &at, domainmodel.PausedReasonAdmin
		}
		h.s.offerings[12] = twelve
		h.svc.providers = &commitBetweenReads{fakeProviders: h.svc.providers.(fakeProviders), commit: func() {
			h.s.setPricing(10, promptOnly(1))
			h.s.setPricing(11, promptOnly(1))
		}}
		return h
	}

	t.Run("resume", func(t *testing.T) {
		h := setup(t, true)
		if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
			t.Fatalf("resume under acme/other: %v", err)
		}
		if h.s.offerings[12].PausedAt != nil {
			t.Fatal("offering 12 is still paused")
		}
	})

	t.Run("sell_price", func(t *testing.T) {
		h := setup(t, false)
		if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(12), prompt(2), "reprice"); err != nil {
			t.Fatalf("override under acme/other: %v", err)
		}
		if got := domainmodel.PricingHash(h.s.offerings[12].Pricing.Lines); got != domainmodel.PricingHash(prompt(2).Lines) {
			t.Fatal("offering 12 was not repriced")
		}
	})
}

// fallbackOnly is the bot's B1 scenario: acme/m is a live text model whose
// only routable offering, 10, has no legacy price, so admission prices its
// requests at the model-wide rate of the key (domainmodel.ModelKeyRate).
// That rate comes from 11, an active offering on the disabled provider 71:
// routing never selects it, but its price is still read. 12 is inactive and
// counts for neither.
func fallbackOnly(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.s.setPricing(10, domainmodel.Pricing{})
	h.svc.providers.(fakeProviders)[71].Active = false
	return h
}

// A prompt-only override on the disabled-provider offering passes a guard
// that judges only offerings' own prices, then every text request on acme/m
// is refused by admission: the model-wide rate it falls back to has lost its
// completion rate. The guard judges the routed offering at that rate before
// and after the write and refuses it with 409, nothing written. An override
// that keeps the rate complete is allowed.
func TestRoutedGuardJudgesTheModelKeyFallbackRate(t *testing.T) {
	h := fallbackOnly(t)
	_, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), promptOnly(5), "prompt only")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 10") || !strings.Contains(err.Error(), "model-wide rate") {
		t.Fatalf("refusal %v; want it to name the routed offering 10 and the model-wide rate", err)
	}
	if got := h.s.offerings[11].Pricing; domainmodel.PricingHash(got.Lines) != domainmodel.PricingHash(prompt(1).Lines) {
		t.Fatalf("a refused write still mirrored %+v", got)
	}
	if open, _ := openSellVersionID(ctx(), reposOf(h.s), 1, uptr(11)); open != 0 {
		t.Fatal("a refused override write left a sell version open")
	}
	if len(h.s.offerings[10].Pricing.Lines) != 0 {
		t.Fatal("a refused write priced offering 10")
	}

	// Kept complete, the rate still prices every unit text admission requires.
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, uptr(11), prompt(5), "reprice"); err != nil {
		t.Fatalf("an override that keeps the model-wide rate complete: %v", err)
	}
	if got := h.s.offerings[11].Pricing; domainmodel.PricingHash(got.Lines) != domainmodel.PricingHash(prompt(5).Lines) {
		t.Fatalf("offering 11 mirrors %+v; want prompt(5)", got)
	}

	// Deactivating 11 takes its price out of the rate, leaving 10
	// unbillable: refused before the write.
	_, err = h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Active: ptrBool(false)}, "off")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !h.s.offerings[11].Active {
		t.Fatal("a refused deactivation still deactivated offering 11")
	}
	// Pausing it leaves the row active and its price in the rate.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pause of the rate's source: %v", err)
	}
}

// The model-wide rate before the write reads other models' rows as the
// after snapshot does: a row of another model serving the key, repriced
// prompt-only by a commit between the two reads, is not this write's
// doing, and a write on a key it does not move is not refused for it.
func TestRoutedGuardFallbackIgnoresAnotherModelsCommitMeanwhile(t *testing.T) {
	h := newHarness(t)
	h.s.setPricing(10, domainmodel.Pricing{})
	h.s.setPricing(11, domainmodel.Pricing{})
	other := uint(2)
	h.s.offerings[40] = domainmodel.ProviderModel{ID: 40, ProviderID: 70, ModelCatalogID: &other, ModelPublicID: "acme/m",
		ProviderOriginalModelID: "m-other", Active: true, Pricing: prompt(1)}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	twelve := h.s.offerings[12]
	twelve.Active, twelve.Pricing, twelve.PausedAt, twelve.PausedReason = true, domainmodel.Pricing{}, &at, domainmodel.PausedReasonAdmin
	h.s.offerings[12] = twelve
	h.svc.providers = &commitBetweenReads{fakeProviders: h.svc.providers.(fakeProviders), commit: func() {
		h.s.setPricing(40, promptOnly(1))
	}}
	// Resuming the unpriced 12 keeps 10 routed; the rate drops only by 40's
	// commit, which the guard reads on both sides.
	if _, err := h.svc.UpdateOffering(ctx(), "5", 12, OfferingChange{Paused: ptrBool(false)}, "back"); err != nil {
		t.Fatalf("resume while another model's row changed: %v", err)
	}
}

// Go-live reads each key's model-wide rate the way the routed guard does
// (rowsServingKeys): with the routed offering unpriced, the complete active
// row of the model on a disabled provider bills it, so the draft goes live;
// made prompt-only, the same draft is blocked.
func TestChangeLifecycleJudgesGoLiveAtTheModelKeyRate(t *testing.T) {
	h := newHarness(t)
	m := h.s.models[1]
	m.Lifecycle = domainmodel.LifecycleDraft
	h.s.models[1] = m
	if _, err := h.svc.AppendSellPrice(ctx(), "5", 1, nil, prompt(100), "price"); err != nil {
		t.Fatal(err)
	}
	h.s.setPricing(10, domainmodel.Pricing{})
	h.s.setPricing(11, promptOnly(3))
	h.svc.providers.(fakeProviders)[71].Active = false

	_, _, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleLive, "launch")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 10") || !strings.Contains(err.Error(), "model-wide rate") {
		t.Fatalf("refusal %v; want it to name offering 10 and the model-wide rate", err)
	}

	h.s.setPricing(11, prompt(3))
	got, warnings, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleLive, "launch")
	if err != nil || got.Lifecycle != domainmodel.LifecycleLive || len(warnings) != 0 {
		t.Fatalf("complete model-wide rate: go-live = %+v, %v, %v; want live with no warning", got, warnings, err)
	}
}

// sharedKeyHarness is newHarness plus a second live model "acme/m-alt"
// (id 2) whose offering 20, on provider 80, serves the same key "acme/m"
// with a prompt-only legacy price of 5: legacy sync attaches one normalized
// upstream key to two models when providers report different canonical
// slugs. Model 1's offering 10 costs 1 per unit (the cheapest), 11 costs 9
// (the expensive billable sibling).
func sharedKeyHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	ten, eleven := h.s.offerings[10], h.s.offerings[11]
	eleven.Pricing = prompt(9)
	h.s.offerings[11] = eleven
	h.s.offerings[10] = ten
	live := true
	h.s.models[2] = domainmodel.ModelCatalog{ID: 2, PublicID: "acme/m-alt", ModelDisplayName: "M alt", Lifecycle: domainmodel.LifecycleLive, Active: &live}
	alt := uint(2)
	h.s.offerings[20] = domainmodel.ProviderModel{
		ID: 20, ProviderID: 80, ModelCatalogID: &alt, ModelPublicID: "acme/m", ModelDisplayName: "M", ProviderOriginalModelID: "m-alt",
		Active: true, PricingSource: domainmodel.PricingSourceSynced,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"}}},
	}
	h.svc.providers.(fakeProviders)[80] = &domainmodel.Provider{ID: 80, Active: true, Kind: domainmodel.ProviderCustom, DisplayName: "Q"}
	return h
}

// The bot's scenario: pausing model 1's cheapest offering leaves inference
// choosing between 11 (9 per unit) and model 2's offering 20 (5, prompt
// only) for the shared key, and it picks 20, which admission refuses for a
// text request. The guard evaluates the key's whole candidate set, every
// listed model's offerings of the key, so the pause is refused; before, it
// saw only model 1's offerings and let 11 stand in.
func TestRoutedGuardChecksEveryModelServingASharedKey(t *testing.T) {
	h := sharedKeyHarness(t)
	_, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 20") {
		t.Fatalf("refusal %v does not name offering 20, the one routing would select", err)
	}
	if h.s.offerings[10].PausedAt != nil {
		t.Fatal("a refused pause paused the offering")
	}
	if h.s.locks[2] == 0 {
		t.Fatal("the write did not lock model 2, which serves the shared key")
	}

	// A draft (inactive) model's offering of the key is no candidate:
	// inference hides it, so the pause routes to 11 and is allowed.
	m2 := h.s.models[2]
	off := false
	m2.Lifecycle, m2.Active = domainmodel.LifecycleDraft, &off
	h.s.models[2] = m2
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pausing with only a draft's offering on the key: %v", err)
	}
}

// The same candidate set judges a write checked after it: activating model
// 2's cheap prompt-only offering, through model 2, would route the shared
// key away from model 1's billable 10.
func TestRoutedGuardAfterWriteSeesOtherModelsOfTheKey(t *testing.T) {
	h := sharedKeyHarness(t)
	twenty := h.s.offerings[20]
	twenty.Active = false
	twenty.Pricing = domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 0, Currency: "USD"}}}
	h.s.offerings[20] = twenty
	_, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Active: ptrBool(true)}, "launch")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if h.s.offerings[20].Active {
		t.Fatal("a refused activation activated the offering")
	}
	if h.s.locks[1] == 0 {
		t.Fatal("the write did not lock model 1, which serves the shared key")
	}
}

// The models serving the keys are read before their locks are taken, so they
// are read again under the locks: a model that started serving the key in
// between holds a lock the write did not take, and the write is refused as a
// conflict to retry instead of locking it out of ascending order.
func TestKeyModelLocksRefuseAModelThatJoinedTheKeyMeanwhile(t *testing.T) {
	h := sharedKeyHarness(t)
	h.s.afterLock = func(s *store) {
		live := true
		s.models[3] = domainmodel.ModelCatalog{ID: 3, PublicID: "acme/m-new", Lifecycle: domainmodel.LifecycleLive, Active: &live}
		three := uint(3)
		s.offerings[30] = domainmodel.ProviderModel{ID: 30, ProviderID: 80, ModelCatalogID: &three, ModelPublicID: "acme/m",
			ProviderOriginalModelID: "m-new", Active: true, Pricing: prompt(1)}
	}
	_, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "started serving") {
		t.Fatalf("error %v; want the retry conflict", err)
	}
	if h.s.offerings[11].PausedAt != nil {
		t.Fatal("a refused pause paused the offering")
	}
	if h.s.locks[3] != 0 {
		t.Fatal("model 3, not among the models read before the locks, was locked anyway")
	}
}

// An active offering with no catalog link is routed like a listed model's
// (domainmodel.RoutingCandidates). Unlinked 20, complete and free, is the
// key's only billable route while model 1's offerings are paused: pausing
// or deactivating it would leave the key with no route, so both are refused.
// Once model 1's 11 (9 per unit) serves again, pausing 20 is allowed.
func TestRoutedGuardProtectsAnOfferingWithNoModel(t *testing.T) {
	h := sharedKeyHarness(t)
	// 20 becomes the key's one billable route: complete and cheapest; the
	// model's own offerings are paused.
	twenty := h.s.offerings[20]
	twenty.ModelCatalogID = nil
	twenty.Pricing = prompt(0)
	h.s.offerings[20] = twenty
	at := time.Now()
	for _, id := range []uint{10, 11} {
		pm := h.s.offerings[id]
		pm.PausedAt, pm.PausedReason = &at, domainmodel.PausedReasonAdmin
		h.s.offerings[id] = pm
	}

	_, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	_, err = h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Active: ptrBool(false)}, "retire")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if pm := h.s.offerings[20]; pm.PausedAt != nil || !pm.Active {
		t.Fatal("a refused write changed the unlinked offering")
	}
	if h.s.locks[1] == 0 {
		t.Fatal("the write did not lock model 1, which serves the key")
	}

	// With 11 serving again (billable at 9), pausing 20 routes to 11: allowed.
	eleven := h.s.offerings[11]
	eleven.PausedAt, eleven.PausedReason = nil, ""
	h.s.offerings[11] = eleven
	if _, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pausing the unlinked offering with a billable route left: %v", err)
	}
}

// An offering with no model (a routing name too long for a model id stays
// unlinked) is still routed and charged its legacy price, so it is priced
// through SetUnlinkedOfferingPrice, guarded as a sell-price write: a price
// other than the one the editor read is the stale-version 409; a
// prompt-only price on the key's only billable route is refused by the
// routed guard; a complete one is written (manual, with a legacy cost
// before cutover) under the lock of the model serving the key. An offering
// of a model is refused: its price is the model's.
func TestSetUnlinkedOfferingPriceIsGuardedLikeASellPrice(t *testing.T) {
	h := sharedKeyHarness(t)
	twenty := h.s.offerings[20]
	twenty.ModelCatalogID = nil
	twenty.Pricing = prompt(0)
	h.s.offerings[20] = twenty
	at := time.Now()
	for _, id := range []uint{10, 11} {
		pm := h.s.offerings[id]
		pm.PausedAt, pm.PausedReason = &at, domainmodel.PausedReasonAdmin
		h.s.offerings[id] = pm
	}

	_, err := h.svc.SetUnlinkedOfferingPrice(ctx(), "5", 20, prompt(7), nil, prompt(2), "stale")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("got %v; want the stale-version conflict", err)
	}
	_, err = h.svc.SetUnlinkedOfferingPrice(ctx(), "5", 20, prompt(0), nil, promptOnly(2), "prompt only")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 20") {
		t.Fatalf("got %v; want the routed guard naming offering 20", err)
	}
	if got := h.s.offerings[20].Pricing; len(got.Lines) != 2 || got.Lines[0].Amount != 0 {
		t.Fatalf("a refused write changed offering 20 to %v", got)
	}

	pm, err := h.svc.SetUnlinkedOfferingPrice(ctx(), "5", 20, prompt(0), nil, prompt(2), "reprice")
	if err != nil {
		t.Fatal(err)
	}
	if pm.Pricing.Lines[0].Amount != 2 || pm.PricingSource != domainmodel.PricingSourceManual {
		t.Fatalf("offering 20 is %v (%s); want 2, manual", pm.Pricing, pm.PricingSource)
	}
	if c := h.openLegacy(20); c == nil || c.Price.Lines[0].Amount != 2 {
		t.Fatalf("offering 20's open legacy cost is %+v; want 2", c)
	}
	if h.s.locks[1] == 0 {
		t.Fatal("the write did not lock model 1, which serves the key")
	}

	_, err = h.svc.SetUnlinkedOfferingPrice(ctx(), "5", 10, prompt(1), nil, prompt(3), "linked")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "belongs to model 1") {
		t.Fatalf("got %v; want the linked-offering refusal", err)
	}
}

// Resuming an unlinked prompt-only offering that would take the key from a
// billable one is refused, as for a linked one.
func TestRoutedGuardRefusesResumingAnUnlinkedOfferingThatTakesTheKey(t *testing.T) {
	h := sharedKeyHarness(t)
	twenty := h.s.offerings[20]
	twenty.ModelCatalogID = nil
	twenty.Pricing = promptOnly(0)
	at := time.Now()
	twenty.PausedAt, twenty.PausedReason = &at, domainmodel.PausedReasonAdmin
	h.s.offerings[20] = twenty
	_, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Paused: ptrBool(false)}, "back")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if h.s.offerings[20].PausedAt == nil {
		t.Fatal("a refused resume resumed the offering")
	}
}

// retiredFallback is sharedKeyHarness with model 2 retired: its offering 20
// is no routing candidate, but active and complete at 5 it is the only row
// pricing the key, so it sets the model-wide rate admission charges model
// 1's unpriced offerings 10 and 11, routing's choice.
func retiredFallback(t *testing.T) *harness {
	t.Helper()
	h := sharedKeyHarness(t)
	h.s.setPricing(10, domainmodel.Pricing{})
	h.s.setPricing(11, domainmodel.Pricing{})
	h.s.setPricing(20, prompt(5))
	m2 := h.s.models[2]
	off := false
	m2.Lifecycle, m2.Active = domainmodel.LifecycleRetired, &off
	h.s.models[2] = m2
	return h
}

// A write to a retired model's offering that feeds a live key's model-wide
// rate is guarded like a live model's: deactivating it, or a prompt-only
// override the mirror writes onto it, would leave the routed offering 10
// unbillable, so both are refused and nothing is written; a pause keeps the
// row in the rate and a complete override keeps the rate complete.
func TestRoutedGuardProtectsAFallbackRateFromANonLiveModel(t *testing.T) {
	h := retiredFallback(t)
	_, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Active: ptrBool(false)}, "off")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 10") {
		t.Fatalf("refusal %v; want it to name offering 10, the routed one", err)
	}
	if !h.s.offerings[20].Active {
		t.Fatal("a refused deactivation deactivated offering 20")
	}
	_, err = h.svc.AppendSellPrice(ctx(), "5", 2, uptr(20), promptOnly(5), "prompt only")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if got := h.s.offerings[20].Pricing; domainmodel.PricingHash(got.Lines) != domainmodel.PricingHash(prompt(5).Lines) {
		t.Fatalf("a refused override still mirrored %+v onto offering 20", got)
	}
	if h.s.locks[1] == 0 {
		t.Fatal("the write did not lock model 1, which serves the key")
	}

	if _, err := h.svc.AppendSellPrice(ctx(), "5", 2, uptr(20), prompt(7), "reprice"); err != nil {
		t.Fatalf("a complete override on the retired model's offering: %v", err)
	}
	if _, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pausing the rate's source keeps it in the rate: %v", err)
	}

	// With model 1's 11 priced, the rate no longer matters to routing (11
	// is selected on its own price), so the deactivation goes through.
	h.s.setPricing(11, prompt(9))
	if _, err := h.svc.UpdateOffering(ctx(), "5", 20, OfferingChange{Active: ptrBool(false)}, "off"); err != nil {
		t.Fatalf("deactivating with the routed offering billable on its own price: %v", err)
	}
}

// Retiring model 1 takes its offerings out of routing; model 2's prompt-only
// offering 20 then serves the shared key alone and admission refuses it for
// text, so the retirement is refused naming it. With 20 inactive the key is
// left with no offering at all: withdrawn with the model, allowed.
func TestRetiringChecksTheRoutesThatSurviveOnOtherCatalogs(t *testing.T) {
	h := sharedKeyHarness(t)
	_, _, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleRetired, "sunset")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 20") {
		t.Fatalf("refusal %v; want it to name offering 20, which routing would select", err)
	}
	if h.s.models[1].Lifecycle != domainmodel.LifecycleLive {
		t.Fatal("a refused retirement retired the model")
	}
	if h.s.locks[2] == 0 {
		t.Fatal("the retirement did not lock model 2, which serves the key")
	}

	// Complete at 5, 20 is billable: the surviving route is fine.
	h.s.setPricing(20, prompt(5))
	if _, _, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleRetired, "sunset"); err != nil {
		t.Fatalf("retiring with a billable surviving route: %v", err)
	}
}

func TestRetiringWithdrawsAKeyNothingElseServes(t *testing.T) {
	h := sharedKeyHarness(t)
	twenty := h.s.offerings[20]
	twenty.Active = false
	h.s.offerings[20] = twenty
	if _, _, err := h.svc.ChangeLifecycle(ctx(), "5", 1, domainmodel.LifecycleRetired, "sunset"); err != nil {
		t.Fatalf("retiring the only model serving the key: %v", err)
	}
	if h.s.models[1].Lifecycle != domainmodel.LifecycleRetired {
		t.Fatal("the model was not retired")
	}
}

// A draft's active priced offering 20 supplies the model-wide rate of the
// key "acme/m" that admission charges model 1's unpriced routed offering
// 10. Renaming the draft moves 20 to the new id and out of that rate, so
// the rename is refused naming 10 and nothing is written; with 10's sibling
// 11 priced on its own the rate no longer matters and the rename goes
// through.
func TestRenamingADraftKeepsTheRoutesOfItsOldKeyBillable(t *testing.T) {
	h := retiredFallback(t)
	m2 := h.s.models[2]
	m2.Lifecycle = domainmodel.LifecycleDraft
	h.s.models[2] = m2
	newID := "acme/m-renamed"
	_, err := h.svc.UpdateModel(ctx(), "5", 2, ModelAttributes{PublicID: &newID}, "rename")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 10") {
		t.Fatalf("refusal %v; want it to name offering 10, the routed one", err)
	}
	if got := h.s.offerings[20].ModelPublicID; got != "acme/m" {
		t.Fatalf("a refused rename re-keyed offering 20 to %q", got)
	}
	if h.s.locks[1] == 0 {
		t.Fatal("the rename did not lock model 1, which serves the old key")
	}

	h.s.setPricing(11, prompt(9))
	got, err := h.svc.UpdateModel(ctx(), "5", 2, ModelAttributes{PublicID: &newID}, "rename")
	if err != nil || got.PublicID != newID {
		t.Fatalf("renaming with the routed offering billable on its own price = %+v, %v", got, err)
	}
	if h.s.offerings[20].ModelPublicID != newID {
		t.Fatal("the rename did not re-key offering 20")
	}
}

// Legacy sync linked two upstream ids of one provider, keyed differently,
// to one model. Renaming the draft would give both the new id under that
// provider, which ux_provider_model_public_id refuses, so the rename is a
// conflict naming both offerings and nothing is re-keyed.
func TestRenamingADraftRefusesTwoOfferingsOfOneProvider(t *testing.T) {
	h := newHarness(t)
	m := h.s.models[1]
	m.Lifecycle = domainmodel.LifecycleDraft
	h.s.models[1] = m
	eleven := h.s.offerings[11]
	eleven.ProviderID = h.s.offerings[10].ProviderID
	eleven.ModelPublicID = "acme/m-legacy"
	h.s.offerings[11] = eleven

	newID := "acme/renamed"
	_, err := h.svc.UpdateModel(ctx(), "5", 1, ModelAttributes{PublicID: &newID}, "rename")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offerings 10 (acme/m) and 11 (acme/m-legacy)") {
		t.Fatalf("refusal %v; want it to name offerings 10 and 11", err)
	}
	for _, id := range h.offerings {
		if got := h.s.offerings[id].ModelPublicID; got == newID {
			t.Fatalf("a refused rename re-keyed offering %d", id)
		}
	}
	if h.s.models[1].PublicID != "acme/m" {
		t.Fatal("a refused rename renamed the model")
	}
}

// The rename writes the public id alone (SetPublicID), and legacy sync's
// refresh (Update) of a struct read before the rename never writes it, so
// the stored id stays the new one its offerings carry.
func TestALegacyRefreshKeepsARenamedDraftsID(t *testing.T) {
	h := newHarness(t)
	m := h.s.models[1]
	off := false
	m.Lifecycle, m.Active = domainmodel.LifecycleDraft, &off
	h.s.models[1] = m
	stale := m
	newID := "acme/renamed"
	if _, err := h.svc.UpdateModel(ctx(), "5", 1, ModelAttributes{PublicID: &newID}, "rename"); err != nil {
		t.Fatal(err)
	}
	if got := h.s.models[1].PublicID; got != newID {
		t.Fatalf("stored public id %q after the rename; want %q", got, newID)
	}
	if err := reposOf(h.s).Catalogs.Update(ctx(), &stale); err != nil {
		t.Fatal(err)
	}
	if got := h.s.models[1].PublicID; got != newID {
		t.Fatalf("a stale refresh put the public id back to %q", got)
	}
}

// Legacy discovery stored offering 11's price with both text rates and a
// unit this build cannot price, which the billing ceiling refuses whole.
// Pausing the cheaper offering 10 would route the key to 11, so the pause
// is refused naming it and nothing is written.
func TestRoutedGuardRefusesAReplacementPricedWithAnUnknownUnit(t *testing.T) {
	h := newHarness(t)
	unknown := prompt(9)
	unknown.Lines = append(unknown.Lines, domainmodel.PriceLine{Unit: "per_1k_future_tokens", Amount: 3, Currency: "USD"})
	h.s.setPricing(11, unknown)
	_, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance")
	requireType(t, err, platformerrors.ErrorTypeConflict)
	if !strings.Contains(err.Error(), "offering 11") {
		t.Fatalf("refusal %v; want it to name offering 11, which routing would select", err)
	}
	if h.s.offerings[10].PausedAt != nil {
		t.Fatal("a refused pause paused offering 10")
	}
	// Priced on known units only, 11 is a replacement and the pause goes
	// through.
	h.s.setPricing(11, prompt(9))
	if _, err := h.svc.UpdateOffering(ctx(), "5", 10, OfferingChange{Paused: ptrBool(true)}, "maintenance"); err != nil {
		t.Fatalf("pausing with a billable replacement: %v", err)
	}
}

// A price or token limits derived from one upstream model must not land on
// an offering remapped to another after the caller read it. Each write that
// names the upstream id it read (expected upstream) checks it under the
// locks the remap takes too: a remap committed while the write takes its
// locks (afterLock) makes the write a 409 that writes nothing, on an
// override, a token-limit edit and an unlinked offering's price alike; the
// same write with the current upstream id goes through.
func TestWritesConditionalOnTheUpstreamIDRefuseARemappedOffering(t *testing.T) {
	read := "m"
	remap := func(id uint) func(*store) {
		return func(s *store) {
			pm := s.offerings[id]
			pm.ProviderOriginalModelID = "m-remapped"
			s.offerings[id] = pm
		}
	}
	requireStaleUpstream := func(t *testing.T, err error) {
		t.Helper()
		requireType(t, err, platformerrors.ErrorTypeConflict)
		if !strings.Contains(err.Error(), `now forwards to upstream model "m-remapped", not "m"`) {
			t.Fatalf("got %v; want the stale-upstream conflict", err)
		}
	}

	t.Run("override", func(t *testing.T) {
		h := newHarness(t)
		h.s.afterLock = remap(11)
		_, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, uptr(11), uptr(0), &read, prompt(300), "sync-model-pricing")
		requireStaleUpstream(t, err)
		if len(h.s.sells) != 0 || h.s.offerings[11].Pricing.Lines[0].Amount != 1 {
			t.Fatalf("a refused override wrote: sells %+v, pricing %+v", h.s.sells, h.s.offerings[11].Pricing)
		}
		current := "m-remapped"
		if _, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, uptr(11), uptr(0), &current, prompt(300), "sync-model-pricing"); err != nil {
			t.Fatalf("the current upstream id: %v", err)
		}
	})

	t.Run("a model default takes no upstream id", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.svc.AppendSellPriceIfOpen(ctx(), "5", 1, nil, uptr(0), &read, prompt(300), "default")
		requireType(t, err, platformerrors.ErrorTypeValidation)
	})

	t.Run("token limits", func(t *testing.T) {
		h := newHarness(t)
		h.s.afterLock = remap(11)
		limits := domainmodel.TokenLimits{ContextLength: 2000, MaxCompletionTokens: 200}
		_, err := h.svc.UpdateOffering(ctx(), "5", 11, OfferingChange{TokenLimits: &limits, ExpectedUpstreamModelID: &read}, "limits")
		requireStaleUpstream(t, err)
		if h.s.offerings[11].TokenLimits != nil {
			t.Fatalf("a refused edit wrote token limits %+v", h.s.offerings[11].TokenLimits)
		}
	})

	t.Run("unlinked offering price", func(t *testing.T) {
		h := sharedKeyHarness(t)
		twenty := h.s.offerings[20]
		twenty.ModelCatalogID, twenty.ProviderOriginalModelID = nil, "m"
		h.s.offerings[20] = twenty
		h.s.afterLock = remap(20)
		_, err := h.svc.SetUnlinkedOfferingPrice(ctx(), "5", 20, twenty.Pricing, &read, prompt(2), "sync-model-pricing")
		requireStaleUpstream(t, err)
		if domainmodel.PricingHash(h.s.offerings[20].Pricing.Lines) != domainmodel.PricingHash(twenty.Pricing.Lines) {
			t.Fatalf("a refused price wrote %+v", h.s.offerings[20].Pricing)
		}
	})
}
