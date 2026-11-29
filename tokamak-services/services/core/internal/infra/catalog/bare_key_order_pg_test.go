package catalog

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// Two rows with no model serve "acme/tie" at the same lowest price; only the
// lower id prices every unit text admission requires. Moving that row's key
// away and back moves its tuple after the other's, so a query with no ORDER
// BY returns the incomplete row first. The catalog checks judge the tie in id order
// (domainmodel.KeyRouting, RoutedOffering), and both inference lookups, on
// the exact key and on the bare "tie", must return the rows in that order so
// routing selects the offering the checks judged.
func TestBareKeyLookupBreaksTiesInTheGuardsOrderPostgres(t *testing.T) {
	_, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	var providers [2]uint
	for i := range providers {
		require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES (?, 'openai', 'P') RETURNING id`, fmt.Sprintf("prov_tie_%d", i)).Scan(&providers[i]).Error)
	}
	usd := func(unit domainmodel.PriceUnit) domainmodel.PriceLine {
		return domainmodel.PriceLine{Unit: unit, Amount: 5, Currency: "USD"}
	}
	complete := &domainmodel.ProviderModel{PublicID: "pmdl_tie_complete", ProviderID: providers[0], Kind: domainmodel.ProviderOpenAI,
		ModelPublicID: "acme/tie", ModelDisplayName: "Tie", ProviderOriginalModelID: "tie", Active: true,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{usd(domainmodel.Per1KPromptTokens), usd(domainmodel.Per1KCompletionTokens)}}}
	require.NoError(t, repos.Offerings.Create(ctx, complete))
	incomplete := &domainmodel.ProviderModel{PublicID: "pmdl_tie_prompt", ProviderID: providers[1], Kind: domainmodel.ProviderOpenAI,
		ModelPublicID: "acme/tie", ModelDisplayName: "Tie", ProviderOriginalModelID: "tie", Active: true,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{usd(domainmodel.Per1KPromptTokens)}}}
	require.NoError(t, repos.Offerings.Create(ctx, incomplete))
	require.Less(t, complete.ID, incomplete.ID)
	// Two updates of an indexed column (no HOT update), so the row's heap
	// tuple and its index entries both move after the other row's.
	require.NoError(t, db.Exec(`UPDATE provider_models SET model_public_id = 'acme/tie-moved' WHERE id = ?`, complete.ID).Error)
	require.NoError(t, db.Exec(`UPDATE provider_models SET model_public_id = 'acme/tie' WHERE id = ?`, complete.ID).Error)
	var stored []uint
	require.NoError(t, db.Raw(`SELECT id FROM provider_models WHERE model_public_id = 'acme/tie' AND active`).Scan(&stored).Error)
	require.Equal(t, []uint{incomplete.ID, complete.ID}, stored, "precondition: storage order puts the incomplete row first")

	rt, err := domainmodel.ReadKeyRouting(ctx, repos.Offerings, repos.Catalogs, activeProviders{}, []string{"acme/tie"})
	require.NoError(t, err)
	judged := rt.Routed("acme/tie", 0)
	require.NotNil(t, judged)
	require.Equal(t, complete.ID, judged.ID)

	svc := domainmodel.NewProviderModelService(modelrepo.NewProviderModelGormRepository(transaction.NewDatabase(db)), repos.Catalogs)
	exact, err := svc.FindActiveByModelKey(ctx, "acme/tie")
	require.NoError(t, err)
	bare, err := svc.FindByBareModelKey(ctx, "tie")
	require.NoError(t, err)
	for name, rows := range map[string][]*domainmodel.ProviderModel{"exact": exact, "bare": bare} {
		require.Len(t, rows, 2, name)
		sel := domainmodel.LegacySelect(rows)
		require.NotNil(t, sel, name)
		require.Equal(t, judged.ID, sel.ID, "%s-key lookup selects offering %d; the guard judged %d", name, sel.ID, judged.ID)
	}
}
