package pricesource

import (
	"context"
	"fmt"
	"sort"
	"strings"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

// Preflight problems, one per offering that cannot be served at an offering
// price.
const (
	ProblemNoModel    = "no model: a sell price needs one (link the offering to a model)"
	ProblemNoSell     = "no sell price version (set a model default or an override)"
	ProblemNoCost     = "no cost version (set a cost)"
	ProblemUnbillable = "the sell price does not price every unit its dialect requires"
)

// Violation is one routable offering PRICE_SOURCE=offerings cannot price.
type Violation struct {
	OfferingID uint
	PublicID   string
	ModelKey   string
	Problems   []string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s (%s, id %d): %s", v.PublicID, v.ModelKey, v.OfferingID, strings.Join(v.Problems, "; "))
}

// Report is what Preflight found.
type Report struct {
	// Checked counts the routable offerings examined.
	Checked    int
	Violations []Violation
}

// Ready reports that every routable offering can be priced from its
// versions.
func (r Report) Ready() bool { return len(r.Violations) == 0 }

// Summary lists the violations, for a boot error or a log line.
func (r Report) Summary() string {
	parts := make([]string, 0, len(r.Violations))
	for _, v := range r.Violations {
		parts = append(parts, v.String())
	}
	return strings.Join(parts, " | ")
}

// EligibleRows lists the rows inference can route to, provider state aside
// (model.ProviderModelService.FindInferenceEligible).
type EligibleRows interface {
	FindInferenceEligible(ctx context.Context) ([]*domainmodel.ProviderModel, error)
}

// ActiveProviders lists the providers that serve.
type ActiveProviders interface {
	FindAllActiveProviders(ctx context.Context) ([]*domainmodel.Provider, error)
}

// Preflight checks that PRICE_SOURCE=offerings can price every routable
// offering (eligible, on an active provider): it has a model, an open sell
// version (its override or the model default), an open cost version, and
// a sell price that carries every unit its dialect requires
// (domainmodel.AdmissionBillable on the sell price alone, never another
// row's). Boot refuses PRICE_SOURCE=offerings unless the report is Ready,
// so the cutover never charges a routable offering from a price it does
// not have; the offerings backfill (cmd/backfill_model_offerings) is what
// gives every priced row its versions.
//
// It reads the versions with no cache (offeringprice.Load), at READ
// COMMITTED like every boot read: an offering priced or activated while it
// runs is judged by what it read, and an offering activated later goes
// through the catalog admin's go-live and activation checks, which require
// a sell price.
func Preflight(ctx context.Context, providers ActiveProviders, rows EligibleRows, prices domainmodel.OfferingPriceRepository) (Report, error) {
	var report Report
	active, err := providers.FindAllActiveProviders(ctx)
	if err != nil {
		return report, fmt.Errorf("pricesource: list active providers: %w", err)
	}
	serving := map[uint]bool{}
	for _, p := range active {
		if p != nil {
			serving[p.ID] = true
		}
	}
	all, err := rows.FindInferenceEligible(ctx)
	if err != nil {
		return report, fmt.Errorf("pricesource: list routable offerings: %w", err)
	}
	routable := make([]*domainmodel.ProviderModel, 0, len(all))
	for _, pm := range all {
		if pm.Eligible() && serving[pm.ProviderID] {
			routable = append(routable, pm)
		}
	}
	sort.Slice(routable, func(i, j int) bool { return routable[i].ID < routable[j].ID })
	report.Checked = len(routable)
	if len(routable) == 0 {
		return report, nil
	}
	resolved, err := offeringprice.Load(ctx, prices, routable)
	if err != nil {
		return report, fmt.Errorf("pricesource: read the offering price versions: %w", err)
	}
	for _, pm := range routable {
		if v, bad := judge(pm, resolved[pm.ID]); bad {
			report.Violations = append(report.Violations, v)
		}
	}
	return report, nil
}

// Problems is why PRICE_SOURCE=offerings cannot price pm from its resolved
// versions r (nil when it can): the one rule the boot preflight, the
// catalog admin's in-transaction guards and inbox sync's resume apply to an
// offering that is or becomes routable.
func Problems(pm *domainmodel.ProviderModel, r offeringprice.Resolved) []string {
	v, _ := judge(pm, r)
	return v.Problems
}

// judge is Preflight's verdict on one routable offering.
func judge(pm *domainmodel.ProviderModel, r offeringprice.Resolved) (Violation, bool) {
	v := Violation{OfferingID: pm.ID, PublicID: pm.PublicID, ModelKey: pm.ModelPublicID}
	if pm.ModelCatalogID == nil {
		v.Problems = append(v.Problems, ProblemNoModel)
	}
	if !r.SellPriced {
		if pm.ModelCatalogID != nil {
			v.Problems = append(v.Problems, ProblemNoSell)
		}
	} else {
		priced := *pm
		priced.Pricing = r.Sell
		if !domainmodel.AdmissionBillable(&priced, nil) {
			v.Problems = append(v.Problems, ProblemUnbillable)
		}
	}
	if !r.CostPriced {
		v.Problems = append(v.Problems, ProblemNoCost)
	}
	return v, len(v.Problems) > 0
}
