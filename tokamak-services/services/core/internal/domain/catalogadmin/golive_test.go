package catalogadmin

import (
	"strings"
	"testing"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

func lines(pairs ...any) domainmodel.Pricing {
	p := domainmodel.Pricing{}
	for i := 0; i < len(pairs); i += 2 {
		p.Lines = append(p.Lines, domainmodel.PriceLine{Unit: pairs[i].(domainmodel.PriceUnit), Amount: domainmodel.MicroUSD(pairs[i+1].(int)), Currency: "USD"})
	}
	return p
}

// readyInput is a draft model that passes every check, under legacy
// admission: one active offering on an active provider with a legacy price,
// a default sell price, and a cost the sell prices.
func readyInput() GoLiveInput {
	modelID := uint(10)
	return GoLiveInput{
		Model:           &domainmodel.ModelCatalog{ID: modelID, PublicID: "acme/m", Lifecycle: domainmodel.LifecycleDraft},
		HasDefaultSell:  true,
		LegacyAdmission: true,
		Offerings: []*domainmodel.ProviderModel{
			{ID: 1, ProviderID: 7, ModelCatalogID: &modelID, ModelPublicID: "acme/m", ProviderOriginalModelID: "m", Active: true,
				Pricing: lines(domainmodel.Per1KPromptTokens, 200, domainmodel.Per1KCompletionTokens, 400)},
		},
		ProviderActive: map[uint]bool{7: true},
		Resolved: map[uint]offeringprice.Resolved{1: {
			Sell: lines(domainmodel.Per1KPromptTokens, 200, domainmodel.Per1KCompletionTokens, 400), SellPriced: true,
			Cost: lines(domainmodel.Per1KPromptTokens, 100, domainmodel.Per1KCompletionTokens, 300), CostPriced: true,
		}},
	}
}

func TestGoLivePassesAReadyModel(t *testing.T) {
	blocks, warnings := CheckGoLive(readyInput())
	if len(blocks) != 0 || len(warnings) != 0 {
		t.Fatalf("ready model: blocks %v, warnings %v; want none", blocks, warnings)
	}
}

func TestGoLiveBlockingRules(t *testing.T) {
	paused := time.Now()
	for name, tc := range map[string]struct {
		mutate func(*GoLiveInput)
		want   string
	}{
		"alias taken":     {func(in *GoLiveInput) { in.AliasTaken = true }, "alias"},
		"route taken":     {func(in *GoLiveInput) { in.RouteTaken = true }, "routes to an offering of another model"},
		"no legacy price": {func(in *GoLiveInput) { in.Offerings[0].Pricing = domainmodel.Pricing{} }, "has no billing price (provider_models.pricing)"},
		// Text admission refuses a catalog with no completion-token rate,
		// so a per_request or prompt-only legacy price is no billing price.
		"per_request legacy price only": {func(in *GoLiveInput) {
			in.Offerings[0].Pricing = lines(domainmodel.PerRequest, 1000)
		}, "has no billing price (provider_models.pricing)"},
		"prompt legacy price only": {func(in *GoLiveInput) {
			in.Offerings[0].Pricing = lines(domainmodel.Per1KPromptTokens, 200)
		}, "has no billing price (provider_models.pricing)"},
		"no default":        {func(in *GoLiveInput) { in.HasDefaultSell = false }, "default sell price"},
		"no offering":       {func(in *GoLiveInput) { in.Offerings = nil }, "no offering is eligible"},
		"inactive offering": {func(in *GoLiveInput) { in.Offerings[0].Active = false }, "no offering is eligible"},
		"paused offering": {func(in *GoLiveInput) {
			in.Offerings[0].PausedAt, in.Offerings[0].PausedReason = &paused, domainmodel.PausedReasonAdmin
		}, "no offering is eligible"},
		"inactive provider": {func(in *GoLiveInput) { in.ProviderActive[7] = false }, "no offering is eligible"},
		"cost unit the sell does not price": {func(in *GoLiveInput) {
			r := in.Resolved[1]
			r.Cost = lines(domainmodel.Per1KPromptTokens, 100, domainmodel.Per1KCacheReadTokens, 10)
			in.Resolved[1] = r
		}, string(domainmodel.Per1KCacheReadTokens)},
		"eligible offering not priced": {func(in *GoLiveInput) {
			in.Resolved[1] = offeringprice.Resolved{}
		}, "no sell price"},
	} {
		t.Run(name, func(t *testing.T) {
			in := readyInput()
			tc.mutate(&in)
			blocks, _ := CheckGoLive(in)
			if len(blocks) == 0 || !strings.Contains(strings.Join(blocks, "\n"), tc.want) {
				t.Fatalf("blocks %v; want one mentioning %q", blocks, tc.want)
			}
		})
	}
}

func TestGoLiveSellBelowCostOnlyWarns(t *testing.T) {
	in := readyInput()
	r := in.Resolved[1]
	r.Sell = lines(domainmodel.Per1KPromptTokens, 50, domainmodel.Per1KCompletionTokens, 400)
	in.Resolved[1] = r
	blocks, warnings := CheckGoLive(in)
	if len(blocks) != 0 {
		t.Fatalf("sell below cost blocked: %v", blocks)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], string(domainmodel.Per1KPromptTokens)) {
		t.Fatalf("warnings %v; want one about %s", warnings, domainmodel.Per1KPromptTokens)
	}
}

// An ineligible offering's cost is not checked: it serves nothing.
func TestGoLiveIgnoresIneligibleOfferingCosts(t *testing.T) {
	in := readyInput()
	modelID := uint(10)
	in.Offerings = append(in.Offerings, &domainmodel.ProviderModel{ID: 2, ProviderID: 7, ModelCatalogID: &modelID, Active: false})
	in.Resolved[2] = offeringprice.Resolved{Cost: lines(domainmodel.PerImage, 5), CostPriced: true}
	if blocks, _ := CheckGoLive(in); len(blocks) != 0 {
		t.Fatalf("an inactive offering's cost blocked go-live: %v", blocks)
	}
}

// Under legacy admission one billable eligible offering is enough; another
// eligible one with no legacy price only warns, since its requests go
// unbilled. After cutover admission reads the versioned price, so neither
// applies.
func TestGoLiveLegacyBillingPrice(t *testing.T) {
	in := readyInput()
	modelID := uint(10)
	in.Offerings = append(in.Offerings, &domainmodel.ProviderModel{ID: 2, ProviderID: 7, ModelCatalogID: &modelID, ModelPublicID: "acme/m", ProviderOriginalModelID: "m2", Active: true})
	in.Resolved[2] = in.Resolved[1]
	blocks, warnings := CheckGoLive(in)
	if len(blocks) != 0 {
		t.Fatalf("one billable offering: blocks %v", blocks)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "offering 2 (m2) has no billing price") {
		t.Fatalf("warnings %v; want one about offering 2", warnings)
	}

	in.LegacyAdmission = false
	in.Offerings[0].Pricing = domainmodel.Pricing{}
	if blocks, warnings := CheckGoLive(in); len(blocks) != 0 || len(warnings) != 0 {
		t.Fatalf("after cutover: blocks %v, warnings %v; want none", blocks, warnings)
	}
}

// A billability refusal names the units the offering's own dialect needs,
// not the text units.
func TestGoLiveBillabilityMessageNamesTheDialectUnits(t *testing.T) {
	for name, tc := range map[string]struct {
		id, want string
	}{
		"text":          {"m", "an input-token and a completion-token rate"},
		"image":         {"dall-e-3", "a per_image or per_request rate"},
		"transcription": {"whisper-1", "a per_1k_audio_input_seconds rate"},
		"realtime":      {"gpt-4o-realtime-preview", "a prompt, a completion, an audio input and an audio output token rate"},
	} {
		in := readyInput()
		in.Offerings[0].ProviderOriginalModelID = tc.id
		in.Offerings[0].Pricing = domainmodel.Pricing{}
		blocks, warnings := CheckGoLive(in)
		if got := strings.Join(blocks, "|"); !strings.Contains(got, "("+tc.want+")") {
			t.Errorf("%s: blocks %q lack %q", name, got, tc.want)
		}
		if got := strings.Join(warnings, "|"); !strings.Contains(got, "("+tc.want+")") {
			t.Errorf("%s: warnings %q lack %q", name, got, tc.want)
		}
	}
}

// Under legacy admission go-live is decided by the offering routing selects
// for each model key (domainmodel.RoutedOffering), not by whether some
// eligible offering is billable: a cheaper prompt-only sibling is selected
// (lowest legacy line) and admission refuses its text requests without
// trying the complete offering, so it blocks, naming that offering, its key
// and its dialect's units. Priced above the complete one it is not selected
// and only warns.
func TestGoLiveBlocksWhenRoutingSelectsAnUnbillableOffering(t *testing.T) {
	in := readyInput()
	modelID := uint(10)
	in.Offerings = append(in.Offerings, &domainmodel.ProviderModel{ID: 2, ProviderID: 7, ModelCatalogID: &modelID, ModelPublicID: "acme/m",
		ProviderOriginalModelID: "m-cheap", Active: true, Pricing: lines(domainmodel.Per1KPromptTokens, 100)})
	in.Resolved[2] = in.Resolved[1]
	blocks, warnings := CheckGoLive(in)
	want := `routing sends "acme/m" to offering 2 (m-cheap), which has no billing price (provider_models.pricing) for every unit admission requires (an input-token and a completion-token rate)`
	if len(blocks) != 1 || !strings.Contains(blocks[0], want) {
		t.Fatalf("cheaper prompt-only sibling: blocks %v; want one %q", blocks, want)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "offering 2 (m-cheap) has no billing price") {
		t.Fatalf("warnings %v; want the existing one about offering 2", warnings)
	}

	in.Offerings[1].Pricing = lines(domainmodel.Per1KPromptTokens, 900)
	if blocks, warnings := CheckGoLive(in); len(blocks) != 0 || len(warnings) != 1 {
		t.Fatalf("dearer prompt-only sibling: blocks %v, warnings %v; want no block and one warning", blocks, warnings)
	}

	in.LegacyAdmission = false
	in.Offerings[1].Pricing = lines(domainmodel.Per1KPromptTokens, 100)
	if blocks, _ := CheckGoLive(in); len(blocks) != 0 {
		t.Fatalf("after cutover: blocks %v; want none", blocks)
	}
}

// Go-live checks every model key the eligible offerings serve, not only the
// first: with acme/m routed to a complete offering and acme/m-mini routed to
// a prompt-only one, it blocks naming acme/m-mini, its routed offering and
// the units it lacks, and nothing about acme/m.
func TestGoLiveBlocksTheUnbillableKeyAmongSeveral(t *testing.T) {
	in := readyInput()
	modelID := uint(10)
	in.Offerings = append(in.Offerings, &domainmodel.ProviderModel{ID: 3, ProviderID: 7, ModelCatalogID: &modelID, ModelPublicID: "acme/m-mini",
		ProviderOriginalModelID: "m-mini", Active: true, Pricing: lines(domainmodel.Per1KPromptTokens, 50)})
	in.Resolved[3] = in.Resolved[1]
	blocks, _ := CheckGoLive(in)
	want := `routing sends "acme/m-mini" to offering 3 (m-mini), which has no billing price (provider_models.pricing) for every unit admission requires (an input-token and a completion-token rate)`
	if len(blocks) != 1 || !strings.Contains(blocks[0], want) {
		t.Fatalf("second key unbillable: blocks %v; want one %q", blocks, want)
	}
	if strings.Contains(blocks[0], `"acme/m"`) {
		t.Fatalf("block %q names the billable key acme/m", blocks[0])
	}
}

// Under legacy admission an eligible offering with no legacy price is
// admitted at the model-wide rate of its key (domainmodel.ModelKeyRate),
// read over every active row serving the key, here one on a disabled
// provider of another model. Complete, that rate bills the routed unpriced
// offering: no block and no warning. Prompt-only, it blocks and warns.
func TestGoLiveJudgesTheRoutedOfferingAtTheModelKeyRate(t *testing.T) {
	in := readyInput()
	in.Offerings[0].Pricing = domainmodel.Pricing{}
	other := uint(99)
	disabled := &domainmodel.ProviderModel{ID: 50, ProviderID: 8, ModelCatalogID: &other, ModelPublicID: "acme/m",
		ProviderOriginalModelID: "m-off", Active: true,
		Pricing: lines(domainmodel.Per1KPromptTokens, 300, domainmodel.Per1KCompletionTokens, 500)}
	in.ProviderActive[8] = false
	in.KeyRows = map[string][]*domainmodel.ProviderModel{"acme/m": {in.Offerings[0], disabled}}
	if blocks, warnings := CheckGoLive(in); len(blocks) != 0 || len(warnings) != 0 {
		t.Fatalf("complete model-wide rate: blocks %v, warnings %v; want none", blocks, warnings)
	}

	disabled.Pricing = lines(domainmodel.Per1KPromptTokens, 300)
	blocks, warnings := CheckGoLive(in)
	if len(blocks) != 1 || !strings.Contains(blocks[0], `routing sends "acme/m" to offering 1 (m)`) || !strings.Contains(blocks[0], "model-wide rate") {
		t.Fatalf("prompt-only model-wide rate: blocks %v; want one naming offering 1 and the model-wide rate", blocks)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "offering 1 (m) has no billing price") {
		t.Fatalf("prompt-only model-wide rate: warnings %v; want one about offering 1", warnings)
	}

	// An inactive row prices nothing for admission.
	disabled.Pricing = lines(domainmodel.Per1KPromptTokens, 300, domainmodel.Per1KCompletionTokens, 500)
	disabled.Active = false
	if blocks, _ := CheckGoLive(in); len(blocks) != 1 {
		t.Fatalf("inactive rate source: blocks %v; want one", blocks)
	}
}

// Going live judges the offering inference would select among every row
// serving each key the model publishes, not only the model's own: here the
// model's billable 9-rate offering competes with another listed catalog's
// prompt-only 5-rate offering of the same key, which routing selects and
// admission refuses for text, so the go-live is blocked. A draft catalog's
// offering is no candidate.
func TestGoLiveChecksEveryCatalogServingTheKey(t *testing.T) {
	in := readyInput()
	in.Offerings[0].Pricing = lines(domainmodel.Per1KPromptTokens, 9, domainmodel.Per1KCompletionTokens, 9)
	other := uint(20)
	in.ProviderActive[8] = true
	competitor := &domainmodel.ProviderModel{ID: 2, ProviderID: 8, ModelCatalogID: &other, ModelPublicID: "acme/m",
		ProviderOriginalModelID: "m-alt", Active: true, Pricing: lines(domainmodel.Per1KPromptTokens, 5)}
	in.KeyRows = map[string][]*domainmodel.ProviderModel{"acme/m": {in.Offerings[0], competitor}}
	in.Listed = map[uint]bool{other: true}
	blocks, _ := CheckGoLive(in)
	found := false
	for _, b := range blocks {
		if strings.Contains(b, "offering 2 (m-alt)") {
			found = true
		}
	}
	if !found {
		t.Fatalf("blocks %v; want the competing catalog's offering 2 named", blocks)
	}

	// An unlinked row is routed too.
	competitor.ModelCatalogID = nil
	if blocks, _ := CheckGoLive(in); len(blocks) == 0 {
		t.Fatal("an unlinked prompt-only offering of the key did not block")
	}

	// A draft catalog's offering is hidden from inference: no block.
	competitor.ModelCatalogID = &other
	in.Listed = map[uint]bool{}
	if blocks, warnings := CheckGoLive(in); len(blocks) != 0 {
		t.Fatalf("a draft catalog's offering blocked: %v (warnings %v)", blocks, warnings)
	}
}

// A second key the model's offerings carry is checked against its own
// candidate set too.
func TestGoLiveChecksAnAlternateKeyAgainstOtherCatalogs(t *testing.T) {
	in := readyInput()
	modelID := in.Model.ID
	in.Offerings = append(in.Offerings, &domainmodel.ProviderModel{ID: 3, ProviderID: 7, ModelCatalogID: &modelID, ModelPublicID: "acme/m-legacy",
		ProviderOriginalModelID: "m-legacy", Active: true, Pricing: lines(domainmodel.Per1KPromptTokens, 9, domainmodel.Per1KCompletionTokens, 9)})
	in.Resolved[3] = in.Resolved[1]
	other := uint(20)
	in.ProviderActive[8] = true
	competitor := &domainmodel.ProviderModel{ID: 4, ProviderID: 8, ModelCatalogID: &other, ModelPublicID: "acme/m-legacy",
		ProviderOriginalModelID: "m-alt", Active: true, Pricing: lines(domainmodel.Per1KPromptTokens, 5)}
	in.KeyRows = map[string][]*domainmodel.ProviderModel{"acme/m": {in.Offerings[0]}, "acme/m-legacy": {in.Offerings[1], competitor}}
	in.Listed = map[uint]bool{other: true}
	blocks, _ := CheckGoLive(in)
	if len(blocks) != 1 || !strings.Contains(blocks[0], `"acme/m-legacy"`) || !strings.Contains(blocks[0], "offering 4") {
		t.Fatalf("blocks %v; want the alternate key routed to offering 4", blocks)
	}
}
