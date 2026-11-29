package pricing

import (
	"context"
	"fmt"
	"sort"

	domainmodel "tokamak/core/internal/domain/model"
)

// ModelEnumerator is the narrow read surface the readiness check needs. Declared
// here rather than taking model.ProviderModelService so the check can be driven
// with a fixture.
type ModelEnumerator interface {
	// FindInferenceEligible returns the rows inference can route to, provider
	// state aside: active, not paused, and of a listed (active, live) catalog
	// or of none, by the predicate every inference lookup applies
	// (model.ProviderModelService.FindInferenceEligible).
	FindInferenceEligible(ctx context.Context) ([]*domainmodel.ProviderModel, error)
	// FindByModelKey returns every row serving a model key, the rows
	// admission takes the key's model-wide rate from (DBSource.LookupCatalog,
	// domainmodel.ModelKeyRate): paused ones and those of any model included.
	FindByModelKey(ctx context.Context, modelPublicID string) ([]*domainmodel.ProviderModel, error)
}

// ProviderEnumerator resolves which providers are actually serving.
type ProviderEnumerator interface {
	FindAllActiveProviders(ctx context.Context) ([]*domainmodel.Provider, error)
}

// ModelDeactivator is the one write DeactivateUnpriced needs.
type ModelDeactivator interface {
	BatchUpdateActive(ctx context.Context, filter domainmodel.ProviderModelFilter, active bool) (int64, error)
}

// UnpricedRow names one servable provider-model row with no usable rate.
type UnpricedRow struct {
	ID       uint
	PublicID string
	Model    string
}

// ReadinessReport is what the boot check found.
//
// NOTE THE TWO DIFFERENT UNITS. Checked and UnpricedRows count provider-model
// ROWS; Unpriced counts distinct model IDs. They differ whenever two rows expose
// the same model id through different providers, so a message that prints
// len(Unpriced) "of" Checked is comparing unlike things and can read as "1 of 2"
// when two rows are broken.
type ReadinessReport struct {
	// Checked is the number of servable provider-model rows examined.
	Checked int

	// UnpricedRows is how many of those rows had no usable rate. Always ≥
	// len(Unpriced), and larger when one model id is unpriced under two providers.
	UnpricedRows int

	// Unpriced names the servable models whose catalog row yields no usable rate,
	// so every request routed to them would be costed at the $3/$6 fallback.
	// Sorted, for a stable message.
	Unpriced []string

	// ToDeactivate are the unpriced rows themselves, what DeactivateUnpriced
	// clears.
	ToDeactivate []UnpricedRow
}

// Ready reports whether every servable model is priced.
func (r ReadinessReport) Ready() bool { return len(r.Unpriced) == 0 }

// CatalogMissing reports that no servable row is priced at all. That is a price
// catalog that was never seeded, not a gap in one, and deactivating every model
// would hide the whole router and lose the record of which models were enabled.
func (r ReadinessReport) CatalogMissing() bool {
	return r.Checked > 0 && r.UnpricedRows == r.Checked
}

// CheckReadiness enumerates the models that could actually be served and reports
// which of them have no usable catalog price.
//
// "SERVABLE" MIRRORS THE ROUTING PREDICATE: an ACTIVE provider-model under an
// ACTIVE provider, for every principal. API-key requests used to resolve inactive
// rows too (SelectProviderModelForModelPublicIDIncludingInactive, plan §5.6), and
// this check then had to count inactive rows as servable. The inference handlers
// now resolve active rows only, so an inactive row cannot be reached and is not
// counted.
//
// The rows are the ones inference can route to (FindInferenceEligible): an
// active offering that is paused, or whose model is a draft, retired or
// deactivated, is hidden from inference, so it is neither counted nor
// deactivated here. A draft's offering activated ahead of its launch keeps
// its staged activation, and a deployment whose only active rows are such
// offerings boots.
//
// The provider filter stays for the same reason: an inactive or missing provider
// cannot serve, and flagging its models would fail boot on catalog rows nobody
// can spend money through.
//
// A row is priced when admission can bound a request routed to it
// (domainmodel.AdmissionBillable): the price admission charges it, its own
// legacy price or, when it has none, the model-wide rate of its key
// (domainmodel.ModelKeyRate) over every active row serving the key, paused
// ones included, carries every unit the offering's dialect requires
// (domainmodel.DialectPrice: its id, then its own price or, when it has
// none, the rate of the rows with its upstream id, never another upstream's
// tariff under the key): a per_image line prices an image offering, a duration
// line a transcription one, prompt and completion a text one. Readiness and
// admission thus judge one predicate: an image-only tariff admission accepts
// is not deactivated at boot. A paused priced offering is no routing
// candidate, but its unpriced eligible sibling borrows its rate, so that
// sibling is priced and boot neither fails nor deactivates it.
//
// THE KEY RATE IS THE ONE LEFT AFTER THE DEACTIVATIONS, in two phases.
// First every servable row with a price of its own is judged on that
// tariff alone; one admission cannot price (an incomplete or invalid
// tariff, such as a unit this build cannot price) is unpriced and leaves
// its key's rate. Then every servable empty-price row is judged against
// the key's rows that remain. An empty-price row is never a donor, so the
// verdicts do not depend on row order. A prompt-only and a completion-only
// row whose lines would together price an unpriced sibling are both
// unpriced themselves, and so is the sibling; CatalogMissing then sees
// every row unpriced before anything is changed, rather than a later boot
// finding a catalog this one emptied.
func CheckReadiness(
	ctx context.Context,
	providers ProviderEnumerator,
	models ModelEnumerator,
) (ReadinessReport, error) {
	var report ReadinessReport
	if providers == nil || models == nil {
		return report, fmt.Errorf("pricing: readiness check needs both a provider and a model source")
	}

	activeProviders, err := providers.FindAllActiveProviders(ctx)
	if err != nil {
		return report, fmt.Errorf("pricing: list active providers: %w", err)
	}
	if len(activeProviders) == 0 {
		// No provider is serving, so no request can reach one and no cost can be
		// mispriced. Reporting ready is correct rather than lenient.
		return report, nil
	}
	servingProvider := make(map[uint]bool, len(activeProviders))
	for _, p := range activeProviders {
		if p != nil {
			servingProvider[p.ID] = true
		}
	}

	rows, err := models.FindInferenceEligible(ctx)
	if err != nil {
		return report, fmt.Errorf("pricing: list provider models: %w", err)
	}

	servable := make([]*domainmodel.ProviderModel, 0, len(rows))
	for _, pm := range rows {
		if pm.Eligible() && servingProvider[pm.ProviderID] {
			servable = append(servable, pm)
		}
	}
	report.Checked = len(servable)

	// off holds the rows this report deactivates; a key's rate is taken
	// from its other rows only. Phase 1 judges every priced row on its own
	// tariff; phase 2 judges every empty-price row against the donors phase
	// 1 left. An empty-price row carries no line, so it is never a donor and
	// phase 2's verdicts do not depend on one another or on row order.
	off := projectedOff{byRow: map[*domainmodel.ProviderModel]bool{}, byID: map[uint]bool{}}
	for _, pm := range servable {
		if pm.LegacyBillable() && !domainmodel.AdmissionBillable(pm, nil) {
			off.add(pm)
		}
	}
	keyRows := map[string][]*domainmodel.ProviderModel{}
	for _, pm := range servable {
		if pm.LegacyBillable() {
			continue
		}
		serving, err := modelKeyRows(ctx, models, keyRows, pm)
		if err != nil {
			return report, err
		}
		if !domainmodel.AdmissionBillable(pm, off.remaining(serving)) {
			off.add(pm)
		}
	}

	unpriced := map[string]struct{}{}
	for _, pm := range servable {
		if !off.has(pm) {
			continue
		}
		name := pm.ModelPublicID
		if name == "" {
			name = pm.PublicID
		}
		report.UnpricedRows++
		unpriced[name] = struct{}{}
		report.ToDeactivate = append(report.ToDeactivate,
			UnpricedRow{ID: pm.ID, PublicID: pm.PublicID, Model: name})
	}

	report.Unpriced = sortedKeys(unpriced)
	return report, nil
}

// DeactivateUnpriced clears the active flag on the report's ToDeactivate rows,
// so a billing-enabled boot takes an unpriced model out of service instead of
// refusing to start. An inactive row is neither listed in /v1/models nor
// resolved by any inference route.
//
// Admission is still the backstop for a row that loses its price under a
// running process: the credit gate finds no rate and refuses a
// credit-authorized request 422 not_safely_billable (AZ-27) before any hold or
// provider contact.
//
// An empty ID list writes nothing. The repository skips an empty IDs filter,
// so passing one through would deactivate every provider model.
func DeactivateUnpriced(ctx context.Context, models ModelDeactivator, report ReadinessReport) (int64, error) {
	if models == nil || len(report.ToDeactivate) == 0 {
		return 0, nil
	}
	ids := make([]uint, 0, len(report.ToDeactivate))
	for _, row := range report.ToDeactivate {
		if row.ID != 0 {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	active := true
	n, err := models.BatchUpdateActive(ctx, domainmodel.ProviderModelFilter{IDs: &ids, Active: &active}, false)
	if err != nil {
		return 0, fmt.Errorf("pricing: deactivate unpriced provider models: %w", err)
	}
	return n, nil
}

// modelKeyRows are the rows serving pm's key, which admission takes the
// model-wide rate from (domainmodel.AdmissionBillable), read once per key,
// and only for a row with no legacy price of its own: admission charges a
// priced row its own price and classifies it by that price, which the key's
// rows do not change.
func modelKeyRows(ctx context.Context, models ModelEnumerator, cache map[string][]*domainmodel.ProviderModel, pm *domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
	if pm.LegacyBillable() {
		return nil, nil
	}
	if rows, ok := cache[pm.ModelPublicID]; ok {
		return rows, nil
	}
	rows, err := models.FindByModelKey(ctx, pm.ModelPublicID)
	if err != nil {
		return nil, fmt.Errorf("pricing: list the rows serving %q: %w", pm.ModelPublicID, err)
	}
	cache[pm.ModelPublicID] = rows
	return rows, nil
}

// projectedOff is the set of rows a readiness report deactivates, by row and
// by database id: a key's rows are read separately from the eligible ones,
// so the same row arrives as another value carrying its id.
type projectedOff struct {
	byRow map[*domainmodel.ProviderModel]bool
	byID  map[uint]bool
}

func (o projectedOff) add(pm *domainmodel.ProviderModel) {
	o.byRow[pm] = true
	if pm.ID != 0 {
		o.byID[pm.ID] = true
	}
}

func (o projectedOff) has(pm *domainmodel.ProviderModel) bool {
	return o.byRow[pm] || (pm.ID != 0 && o.byID[pm.ID])
}

// remaining are the rows of a key that stay after the deactivations.
func (o projectedOff) remaining(rows []*domainmodel.ProviderModel) []*domainmodel.ProviderModel {
	if len(o.byRow) == 0 || rows == nil {
		return rows
	}
	out := make([]*domainmodel.ProviderModel, 0, len(rows))
	for _, row := range rows {
		if row != nil && !o.has(row) {
			out = append(out, row)
		}
	}
	return out
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
