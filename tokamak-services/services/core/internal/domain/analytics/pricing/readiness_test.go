package pricing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

type fakeProviders struct {
	active []*domainmodel.Provider
	err    error
}

func (f fakeProviders) FindAllActiveProviders(context.Context) ([]*domainmodel.Provider, error) {
	return f.active, f.err
}

// fakeModels returns its rows as they are, inactive and paused ones too, so
// a test sees that the check itself skips what inference cannot route.
type fakeModels struct {
	rows   []*domainmodel.ProviderModel
	called bool
	err    error
	keyErr error
}

func (f *fakeModels) FindInferenceEligible(context.Context) ([]*domainmodel.ProviderModel, error) {
	f.called = true
	return f.rows, f.err
}

// FindByModelKey returns every row of key, inactive and paused ones too, as
// the repository does.
func (f *fakeModels) FindByModelKey(_ context.Context, key string) ([]*domainmodel.ProviderModel, error) {
	out := []*domainmodel.ProviderModel{}
	for _, pm := range f.rows {
		if pm.ModelPublicID == key {
			out = append(out, pm)
		}
	}
	return out, f.keyErr
}

func priced(providerID uint, model string) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{
		ProviderID:    providerID,
		ModelPublicID: model,
		Active:        true,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{
			{Unit: domainmodel.Per1KPromptTokens, Amount: 250, Currency: "USD"},
			{Unit: domainmodel.Per1KCompletionTokens, Amount: 1250, Currency: "USD"},
		}},
	}
}

func unpriced(providerID uint, model string) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ProviderID: providerID, ModelPublicID: model, Active: true}
}

// unpricedInactiveRow is a row no inference route resolves, for any principal.
func unpricedInactiveRow(providerID uint, model string) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ProviderID: providerID, ModelPublicID: model, Active: false}
}

// TestCheckReadiness_JudgesTheOfferingsAdmissionDialect: a row is priced when
// admission can bound a request in the dialect the offering serves
// (domainmodel.AdmissionBillable), never by a text-token test alone. An
// image offering priced per image, as the go-live guard and Images
// admission accept it, and a transcription priced per audio second stay in
// service; a cache-only text price, which leaves the generation unpriced,
// and an empty one do not.
func TestCheckReadiness_JudgesTheOfferingsAdmissionDialect(t *testing.T) {
	line := func(u domainmodel.PriceUnit, amount int64) domainmodel.PriceLine {
		return domainmodel.PriceLine{Unit: u, Amount: domainmodel.MicroUSD(amount), Currency: "USD"}
	}
	row := func(id uint, model string, lines ...domainmodel.PriceLine) *domainmodel.ProviderModel {
		return &domainmodel.ProviderModel{ID: id, PublicID: model, ProviderID: 1, ProviderOriginalModelID: model,
			ModelPublicID: model, Active: true, Pricing: domainmodel.Pricing{Lines: lines}}
	}
	models := &fakeModels{rows: []*domainmodel.ProviderModel{
		priced(1, "text"),
		row(2, "gpt-image-1", line(domainmodel.PerImage, 40000)),
		row(3, "whisper-1", line(domainmodel.Per1KAudioInputSeconds, 100)),
		row(4, "cache-only", line(domainmodel.Per1KCacheReadTokens, 25)),
		row(5, "empty"),
	}}
	report, err := CheckReadiness(context.Background(), fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}, models)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if got := strings.Join(report.Unpriced, ","); got != "cache-only,empty" {
		t.Errorf("Unpriced = %v, want [cache-only empty]: an image tariff and a duration tariff are what admission charges", report.Unpriced)
	}
	if report.Checked != 5 || report.UnpricedRows != 2 {
		t.Errorf("Checked = %d, UnpricedRows = %d, want 5 and 2", report.Checked, report.UnpricedRows)
	}
}

// TestCheckReadiness_TranscriptionPricedPerSecondWhateverItsID: an offering
// whose id names no voice model (a Deepgram nova-3) and whose price bills
// audio seconds only is what the transcription endpoint admits, so boot
// keeps it in service, also when it borrows that rate from a sibling of its
// key. A text offering with no token price is still unpriced: a per_request
// line alone does not bound a text request.
func TestCheckReadiness_TranscriptionPricedPerSecondWhateverItsID(t *testing.T) {
	seconds := domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KAudioInputSeconds, Amount: 120, Currency: "USD"}}}
	perRequest := domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.PerRequest, Amount: 10, Currency: "USD"}}}
	models := &fakeModels{rows: []*domainmodel.ProviderModel{
		{ID: 1, PublicID: "nova-3", ProviderID: 1, ProviderOriginalModelID: "nova-3",
			ModelPublicID: "deepgram/nova-3", Category: "Chat", Active: true, Pricing: seconds},
		// Unpriced itself; admission charges it the key's per-second rate.
		{ID: 2, PublicID: "nova-3-b", ProviderID: 1, ProviderOriginalModelID: "nova-3",
			ModelPublicID: "deepgram/nova-3", Active: true},
		{ID: 3, PublicID: "chat-x", ProviderID: 1, ProviderOriginalModelID: "chat-x",
			ModelPublicID: "acme/chat-x", Active: true, Pricing: perRequest},
		{ID: 4, PublicID: "chat-y", ProviderID: 1, ProviderOriginalModelID: "chat-y",
			ModelPublicID: "acme/chat-y", Active: true},
	}}
	report, err := CheckReadiness(context.Background(), fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}, models)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if got := strings.Join(report.Unpriced, ","); got != "acme/chat-x,acme/chat-y" {
		t.Errorf("Unpriced = %v, want [acme/chat-x acme/chat-y]: a per-second tariff prices a transcription offering, nothing but tokens prices a text one", report.Unpriced)
	}
	for _, row := range report.ToDeactivate {
		if row.ID == 1 || row.ID == 2 {
			t.Errorf("boot would deactivate transcription offering %d (%s), which admission prices per audio second", row.ID, row.PublicID)
		}
	}
}

// TestCheckReadiness_AnotherUpstreamsPerSecondRateDoesNotPriceText: under
// one key, an unpriced nova-3 row borrowing its own upstream's per-second
// rate is ready, while an unpriced chat-x row whose key rate carries only
// nova-3's per-second line is a text offering with no token price and is
// deactivated: another upstream's tariff never chooses the dialect.
func TestCheckReadiness_AnotherUpstreamsPerSecondRateDoesNotPriceText(t *testing.T) {
	seconds := domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KAudioInputSeconds, Amount: 120, Currency: "USD"}}}
	models := &fakeModels{rows: []*domainmodel.ProviderModel{
		{ID: 1, PublicID: "nova-3", ProviderID: 1, ProviderOriginalModelID: "nova-3",
			ModelPublicID: "acme/speech", Active: true, Pricing: seconds},
		{ID: 2, PublicID: "nova-3-b", ProviderID: 1, ProviderOriginalModelID: "nova-3",
			ModelPublicID: "acme/speech", Active: true},
		{ID: 3, PublicID: "chat-x", ProviderID: 1, ProviderOriginalModelID: "chat-x",
			ModelPublicID: "acme/speech", Active: true},
	}}
	report, err := CheckReadiness(context.Background(), fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}, models)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if len(report.ToDeactivate) != 1 || report.ToDeactivate[0].ID != 3 {
		t.Fatalf("ToDeactivate = %+v; want only chat-x (3): nova-3-b is priced by its own upstream's per-second rate, chat-x by no token rate", report.ToDeactivate)
	}
}

// TestCheckReadiness_FlagsOnlyServableModels. A model under a disabled provider
// cannot be reached, so no request can be mispriced through it, and flagging it
// is the kind of false positive that gets a boot gate switched off.
func TestCheckReadiness_FlagsOnlyServableModels(t *testing.T) {
	providers := fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}
	models := &fakeModels{rows: []*domainmodel.ProviderModel{
		priced(1, "tokamak-1-preview"),
		unpriced(1, "claude-sonnet-4"),
		// Under provider 2, which is NOT active.
		unpriced(2, "some-disabled-model"),
	}}

	report, err := CheckReadiness(context.Background(), providers, models)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if report.Ready() {
		t.Fatal("an unpriced servable model must fail readiness")
	}
	if len(report.Unpriced) != 1 || report.Unpriced[0] != "claude-sonnet-4" {
		t.Errorf("Unpriced = %v, want exactly [claude-sonnet-4]", report.Unpriced)
	}
	if report.Checked != 2 {
		t.Errorf("Checked = %d, want 2 (the models under the active provider)", report.Checked)
	}
}

// TestCheckReadiness_IgnoresInactiveProviderModels. Routing resolves active
// rows only, for API keys as well as sessions, so an unpriced inactive row
// cannot be reached and must not be reported (or deactivated again).
//
// It used to be the opposite: API-key requests resolved through
// SelectProviderModelForModelPublicIDIncludingInactive (plan §5.6), and this
// check had to count inactive rows. If that lookup ever comes back to an
// inference route, this test and the Active filter must go with it.
func TestCheckReadiness_IgnoresInactiveProviderModels(t *testing.T) {
	providers := fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}
	models := &fakeModels{rows: []*domainmodel.ProviderModel{
		priced(1, "tokamak-1-preview"),
		unpricedInactiveRow(1, "paused-model"),
	}}

	report, err := CheckReadiness(context.Background(), providers, models)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !report.Ready() {
		t.Errorf("an unpriced INACTIVE row is not servable; Unpriced = %v", report.Unpriced)
	}
	if report.Checked != 1 {
		t.Errorf("Checked = %d, want 1 (the active row)", report.Checked)
	}
	if !models.called {
		t.Error("the check must enumerate the rows inference can route to, matching routing")
	}
}

// TestCheckReadiness_IgnoresPausedRows. A paused offering keeps its active
// flag but takes no traffic, so it is not counted.
func TestCheckReadiness_IgnoresPausedRows(t *testing.T) {
	paused := unpriced(1, "paused")
	at := time.Now()
	paused.PausedAt = &at
	report, err := CheckReadiness(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1}}},
		&fakeModels{rows: []*domainmodel.ProviderModel{priced(1, "a"), paused}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !report.Ready() || report.Checked != 1 {
		t.Errorf("a paused row is not servable; report = %+v", report)
	}
}

// TestCheckReadiness_PausedPriceCountsInTheKeyRate. A priced offering A is
// paused while its unpriced sibling B stays eligible: A is no routing
// candidate, but admission charges B the model-wide rate of the key, A's
// price included (AdmissionPricing, ModelKeyRate), so B is priced and boot
// neither refuses nor deactivates it. An inactive row lends nothing.
func TestCheckReadiness_PausedPriceCountsInTheKeyRate(t *testing.T) {
	at := time.Now()
	a := withID(priced(1, "m"), 1, "pm-a")
	a.PausedAt = &at
	b := withID(unpriced(2, "m"), 2, "pm-b")
	providers := fakeProviders{active: []*domainmodel.Provider{{ID: 1}, {ID: 2}}}
	report, err := CheckReadiness(context.Background(), providers, &fakeModels{rows: []*domainmodel.ProviderModel{a, b}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !report.Ready() || report.Checked != 1 || report.CatalogMissing() || len(report.ToDeactivate) != 0 {
		t.Errorf("B borrows the paused A's price; report = %+v", report)
	}

	a.Active = false
	report, err = CheckReadiness(context.Background(), providers, &fakeModels{rows: []*domainmodel.ProviderModel{a, b}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if report.Ready() || len(report.ToDeactivate) != 1 || report.ToDeactivate[0].ID != 2 {
		t.Errorf("an inactive A lends no price; report = %+v", report)
	}
}

// TestCheckReadiness_SurfacesKeyRateFailures. A failed read of a key's rows
// is an error, never a ready report.
func TestCheckReadiness_SurfacesKeyRateFailures(t *testing.T) {
	_, err := CheckReadiness(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1}}},
		&fakeModels{rows: []*domainmodel.ProviderModel{unpriced(1, "m")}, keyErr: errors.New("db down")})
	if err == nil {
		t.Error("a key-rate read failure must be an error, not a ready report")
	}
}

// TestCheckReadiness_CountsRowsAndModelsSeparately. Two broken rows behind one
// model id: reporting only the deduplicated count would understate the repair
// as "1 of 2".
func TestCheckReadiness_CountsRowsAndModelsSeparately(t *testing.T) {
	providers := fakeProviders{active: []*domainmodel.Provider{{ID: 1}, {ID: 2}}}
	models := &fakeModels{rows: []*domainmodel.ProviderModel{
		unpriced(1, "shared-id"),
		unpriced(2, "shared-id"),
		unpricedInactiveRow(1, "shared-id"),
	}}

	report, err := CheckReadiness(context.Background(), providers, models)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if len(report.Unpriced) != 1 || report.Unpriced[0] != "shared-id" {
		t.Errorf("Unpriced = %v, want [shared-id]", report.Unpriced)
	}
	if report.UnpricedRows != 2 || report.Checked != 2 || len(report.ToDeactivate) != 2 {
		t.Errorf("UnpricedRows=%d Checked=%d ToDeactivate=%d, want 2 each (the inactive row is not counted)",
			report.UnpricedRows, report.Checked, len(report.ToDeactivate))
	}
}

// TestCheckReadiness_AllPricedIsReady.
func TestCheckReadiness_AllPricedIsReady(t *testing.T) {
	report, err := CheckReadiness(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1}, {ID: 2}}},
		&fakeModels{rows: []*domainmodel.ProviderModel{priced(1, "a"), priced(2, "b")}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !report.Ready() {
		t.Errorf("all models priced must be ready; unpriced = %v", report.Unpriced)
	}
	if report.Checked != 2 {
		t.Errorf("Checked = %d, want 2", report.Checked)
	}
}

// TestCheckReadiness_NoActiveProviderIsReady. With nothing serving, no request
// can reach a provider and no cost can be mispriced. Reporting ready is correct
// rather than lenient — and failing here would block a fresh deployment that has
// not configured a provider yet.
func TestCheckReadiness_NoActiveProviderIsReady(t *testing.T) {
	report, err := CheckReadiness(context.Background(),
		fakeProviders{},
		&fakeModels{rows: []*domainmodel.ProviderModel{unpriced(1, "unreachable")}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !report.Ready() {
		t.Errorf("no active provider means nothing to mispricing; unpriced = %v", report.Unpriced)
	}
	if report.Checked != 0 {
		t.Errorf("Checked = %d, want 0", report.Checked)
	}
}

// TestCheckReadiness_SurfacesLookupFailures. A check that could not read the
// catalog must not report ready: "I could not tell" and "everything is fine" are
// different answers, and only one of them may let a billing-enabled process boot.
func TestCheckReadiness_SurfacesLookupFailures(t *testing.T) {
	if _, err := CheckReadiness(context.Background(),
		fakeProviders{err: errors.New("db down")}, &fakeModels{}); err == nil {
		t.Error("a provider-list failure must be an error, not a ready report")
	}
	if _, err := CheckReadiness(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1}}},
		&fakeModels{err: errors.New("db down")}); err == nil {
		t.Error("a model-list failure must be an error, not a ready report")
	}
	if _, err := CheckReadiness(context.Background(), nil, nil); err == nil {
		t.Error("a check with no sources cannot report readiness")
	}
}

// TestCheckReadiness_DeduplicatesByModelName. One model exposed through several
// providers should be reported once; a list that repeated it would make a single
// missing price look like several.
func TestCheckReadiness_DeduplicatesByModelName(t *testing.T) {
	report, err := CheckReadiness(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1}, {ID: 2}}},
		&fakeModels{rows: []*domainmodel.ProviderModel{
			unpriced(1, "claude-sonnet-4"),
			unpriced(2, "claude-sonnet-4"),
		}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if len(report.Unpriced) != 1 {
		t.Errorf("Unpriced = %v, want one entry", report.Unpriced)
	}
	if report.Checked != 2 {
		t.Errorf("Checked = %d, want 2 (two rows examined)", report.Checked)
	}
}

type fakeDeactivator struct {
	calls  int
	filter domainmodel.ProviderModelFilter
	active bool
	n      int64
	err    error
}

func (f *fakeDeactivator) BatchUpdateActive(_ context.Context, filter domainmodel.ProviderModelFilter, active bool) (int64, error) {
	f.calls++
	f.filter = filter
	f.active = active
	return f.n, f.err
}

func withID(pm *domainmodel.ProviderModel, id uint, publicID string) *domainmodel.ProviderModel {
	pm.ID = id
	pm.PublicID = publicID
	return pm
}

// TestCheckReadiness_JudgesTheKeyRateLeftAfterItsDeactivations: a
// prompt-only and a completion-only row are each unpriced, and their
// unpriced sibling, which would borrow their lines, is unpriced too once
// they are deactivated. Without another priced model that is a missing
// catalog, refused before anything changes.
func TestCheckReadiness_JudgesTheKeyRateLeftAfterItsDeactivations(t *testing.T) {
	line := func(u domainmodel.PriceUnit) domainmodel.PriceLine {
		return domainmodel.PriceLine{Unit: u, Amount: 5, Currency: "USD"}
	}
	split := func(id uint, lines ...domainmodel.PriceLine) *domainmodel.ProviderModel {
		pm := unpriced(1, "split")
		pm.Pricing = domainmodel.Pricing{Lines: lines}
		return withID(pm, id, fmt.Sprintf("pm-%d", id))
	}
	// The borrower is read first, so a single pass would judge it while the
	// partial rows still count in the key rate.
	rows := []*domainmodel.ProviderModel{
		split(3),
		split(1, line(domainmodel.Per1KPromptTokens)),
		split(2, line(domainmodel.Per1KCompletionTokens)),
	}
	for _, withPriced := range []bool{true, false} {
		all := rows
		if withPriced {
			all = append(append([]*domainmodel.ProviderModel{}, rows...), withID(priced(1, "other"), 4, "pm-4"))
		}
		report, err := CheckReadiness(context.Background(), fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}, &fakeModels{rows: all})
		if err != nil {
			t.Fatalf("CheckReadiness: %v", err)
		}
		if report.UnpricedRows != 3 || len(report.ToDeactivate) != 3 {
			t.Errorf("priced=%v: UnpricedRows = %d, ToDeactivate = %+v; want the three split rows", withPriced, report.UnpricedRows, report.ToDeactivate)
		}
		if report.CatalogMissing() == withPriced {
			t.Errorf("priced=%v: CatalogMissing() = %v", withPriced, report.CatalogMissing())
		}
	}
}

// TestCheckReadiness_AnInvalidTariffIsNoDonorInAnyOrder: under one key, a
// complete tariff, a tariff carrying a unit this build cannot price and an
// empty-price borrower. The invalid tariff is unpriced on its own and is
// no donor, so the borrower is priced from the complete tariff alone: the
// rows stay active, deactivated and active ([true,false,true]) whichever
// order the rows are read in.
func TestCheckReadiness_AnInvalidTariffIsNoDonorInAnyOrder(t *testing.T) {
	complete := withID(priced(1, "mixed"), 1, "pm-complete")
	invalid := withID(unpriced(1, "mixed"), 2, "pm-invalid")
	invalid.Pricing = domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.PriceUnit("per_widget"), Amount: 5, Currency: "USD"},
	}}
	borrower := withID(unpriced(1, "mixed"), 3, "pm-borrower")
	orders := map[string][]*domainmodel.ProviderModel{
		"borrower first": {borrower, invalid, complete},
		"borrower last":  {complete, invalid, borrower},
	}
	for name, rows := range orders {
		t.Run(name, func(t *testing.T) {
			report, err := CheckReadiness(context.Background(), fakeProviders{active: []*domainmodel.Provider{{ID: 1}}}, &fakeModels{rows: rows})
			if err != nil {
				t.Fatalf("CheckReadiness: %v", err)
			}
			off := map[uint]bool{}
			for _, r := range report.ToDeactivate {
				off[r.ID] = true
			}
			got := []bool{!off[1], !off[2], !off[3]}
			if want := []bool{true, false, true}; fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("kept active (complete, invalid, borrower) = %v, want %v", got, want)
			}
		})
	}
}

// TestCheckReadiness_ListsTheRowsToDeactivate. The inactive row is already out
// of service, and the priced row is fine.
func TestCheckReadiness_ListsTheRowsToDeactivate(t *testing.T) {
	report, err := CheckReadiness(context.Background(),
		fakeProviders{active: []*domainmodel.Provider{{ID: 1}}},
		&fakeModels{rows: []*domainmodel.ProviderModel{
			withID(priced(1, "priced"), 1, "pm-priced"),
			withID(unpriced(1, "new-model"), 2, "pm-new"),
			withID(unpricedInactiveRow(1, "old-model"), 3, "pm-old"),
		}})
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	want := []UnpricedRow{{ID: 2, PublicID: "pm-new", Model: "new-model"}}
	if len(report.ToDeactivate) != 1 || report.ToDeactivate[0] != want[0] {
		t.Errorf("ToDeactivate = %+v, want %+v", report.ToDeactivate, want)
	}
	if report.CatalogMissing() {
		t.Error("one priced row means the catalog is installed")
	}
}

// TestReadinessReport_CatalogMissing separates "no price anywhere" from a gap.
func TestReadinessReport_CatalogMissing(t *testing.T) {
	cases := []struct {
		name   string
		report ReadinessReport
		want   bool
	}{
		{"nothing servable", ReadinessReport{}, false},
		{"all priced", ReadinessReport{Checked: 3}, false},
		{"one gap", ReadinessReport{Checked: 37, UnpricedRows: 1}, false},
		{"every row unpriced", ReadinessReport{Checked: 2, UnpricedRows: 2}, true},
	}
	for _, tc := range cases {
		if got := tc.report.CatalogMissing(); got != tc.want {
			t.Errorf("%s: CatalogMissing() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDeactivateUnpriced_TargetsOnlyTheReportedRows pins the filter. The
// repository drops an empty IDs filter, so a write without the ids would
// deactivate every provider model.
func TestDeactivateUnpriced_TargetsOnlyTheReportedRows(t *testing.T) {
	d := &fakeDeactivator{n: 2}
	report := ReadinessReport{ToDeactivate: []UnpricedRow{
		{ID: 7, PublicID: "pm-7", Model: "a"},
		{ID: 0, PublicID: "pm-unsaved", Model: "b"},
		{ID: 9, PublicID: "pm-9", Model: "c"},
	}}
	n, err := DeactivateUnpriced(context.Background(), d, report)
	if err != nil {
		t.Fatalf("DeactivateUnpriced: %v", err)
	}
	if n != 2 || d.calls != 1 || d.active {
		t.Fatalf("n=%d calls=%d active=%v, want 2 rows, one call, active=false", n, d.calls, d.active)
	}
	if d.filter.IDs == nil || len(*d.filter.IDs) != 2 || (*d.filter.IDs)[0] != 7 || (*d.filter.IDs)[1] != 9 {
		t.Errorf("IDs filter = %v, want [7 9] (a zero id is skipped)", d.filter.IDs)
	}
	if d.filter.Active == nil || !*d.filter.Active {
		t.Error("the write must be limited to rows that are still active")
	}
}

// TestDeactivateUnpriced_WritesNothingWithoutIDs is the guard against the
// empty-filter write that would switch every model off.
func TestDeactivateUnpriced_WritesNothingWithoutIDs(t *testing.T) {
	for _, report := range []ReadinessReport{
		{},
		{Unpriced: []string{"no-rows"}},
		{ToDeactivate: []UnpricedRow{{ID: 0, PublicID: "pm-unsaved"}}},
	} {
		d := &fakeDeactivator{}
		if _, err := DeactivateUnpriced(context.Background(), d, report); err != nil {
			t.Fatalf("DeactivateUnpriced: %v", err)
		}
		if d.calls != 0 {
			t.Errorf("report %+v: BatchUpdateActive called %d time(s), want 0", report, d.calls)
		}
	}
}

func TestDeactivateUnpriced_SurfacesWriteFailure(t *testing.T) {
	d := &fakeDeactivator{err: errors.New("db down")}
	report := ReadinessReport{ToDeactivate: []UnpricedRow{{ID: 1}}}
	if _, err := DeactivateUnpriced(context.Background(), d, report); err == nil {
		t.Error("a failed write must be reported")
	}
}
