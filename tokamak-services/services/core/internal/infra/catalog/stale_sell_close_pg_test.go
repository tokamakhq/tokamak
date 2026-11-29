package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
)

// overriddenOffering is a live model "acme/o" with one active offering, a
// default sell price of 100 and an override of 300 on the offering.
type overriddenOffering struct {
	svc             *catalogadmin.Service
	db              *gorm.DB
	model, offering uint
	override        uint
}

func newOverriddenOffering(t *testing.T) overriddenOffering {
	t.Helper()
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	var provider uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_override', 'openai', 'P') RETURNING id`).Scan(&provider).Error)
	m := &domainmodel.ModelCatalog{PublicID: "acme/o", ModelDisplayName: "O"}
	require.NoError(t, repos.Catalogs.Create(ctx, m))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, m.ID, domainmodel.LifecycleLive))
	pm := &domainmodel.ProviderModel{PublicID: "pmdl_override", ProviderID: provider, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &m.ID, ModelPublicID: "acme/o", ModelDisplayName: "O", ProviderOriginalModelID: "o", Active: true,
		Pricing: textPrice(1)}
	require.NoError(t, repos.Offerings.Create(ctx, pm))
	_, err := svc.AppendSellPrice(ctx, "", m.ID, nil, textPrice(100), "launch")
	require.NoError(t, err)
	ov, err := svc.AppendSellPrice(ctx, "", m.ID, &pm.ID, textPrice(300), "premium")
	require.NoError(t, err)
	return overriddenOffering{svc: svc, db: db, model: m.ID, offering: pm.ID, override: ov.ID}
}

// textPrice charges amount per 1K prompt and per 1K completion tokens.
func textPrice(amount domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: amount, Currency: "USD"},
	}}
}

// promptAmount is the offering's stored prompt rate.
func (o overriddenOffering) promptAmount(t *testing.T) int64 {
	t.Helper()
	var amount int64
	require.NoError(t, o.db.Raw(`SELECT (pricing->'lines'->0->>'amount_micro_usd')::bigint FROM provider_models WHERE id = ?`, o.offering).Scan(&amount).Error)
	return amount
}

// openOverride is the id of the offering's open override, 0 when none.
func (o overriddenOffering) openOverride(t *testing.T) uint {
	t.Helper()
	var ids []uint
	require.NoError(t, o.db.Raw(`SELECT id FROM model_sell_prices WHERE provider_model_id = ? AND superseded_at IS NULL`, o.offering).Scan(&ids).Error)
	if len(ids) == 0 {
		return 0
	}
	return ids[0]
}

// A removal confirmed on override 300 after another administrator replaced
// it with 310 is refused as stale and the offering keeps billing 310; one
// confirmed on 310 removes it, and the offering returns to the default.
func TestCloseSellOverrideRefusesAStaleConfirmationPostgres(t *testing.T) {
	o := newOverriddenOffering(t)
	ctx := context.Background()
	newer, err := o.svc.AppendSellPriceIfOpen(ctx, "", o.model, &o.offering, &o.override, nil, textPrice(310), "revised")
	require.NoError(t, err)

	_, err = o.svc.CloseSellOverrideIfOpen(ctx, "", o.offering, &o.override, "back to default")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
	require.Contains(t, err.Error(), "changed since it was read")
	require.Equal(t, newer.ID, o.openOverride(t))
	require.EqualValues(t, 310, o.promptAmount(t))

	_, err = o.svc.CloseSellOverrideIfOpen(ctx, "", o.offering, &newer.ID, "back to default")
	require.NoError(t, err)
	require.Zero(t, o.openOverride(t))
	require.EqualValues(t, 100, o.promptAmount(t))
}

// The check runs under the model lock: a transaction holding it replaces
// the override (300 to 310) while the removal, confirmed on 300, waits for
// the lock. Once it commits the removal reads 310 and is refused. A check
// read before the lock would see 300, pass, and close 310.
func TestCloseSellOverrideChecksTheVersionUnderTheModelLockPostgres(t *testing.T) {
	o := newOverriddenOffering(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	other, pid := holdModelLock(t, ctx, o.db, o.model)
	defer other.Rollback()

	done := make(chan error, 1)
	go func() {
		_, err := o.svc.CloseSellOverrideIfOpen(ctx, "", o.offering, &o.override, "back to default")
		done <- err
	}()
	waitBlockedBy(t, ctx, o.db, pid, done, "the override removal")

	require.NoError(t, other.Exec(`UPDATE model_sell_prices SET superseded_at = now() WHERE id = ?`, o.override).Error)
	var newer uint
	require.NoError(t, other.Raw(`INSERT INTO model_sell_prices(model_catalog_id, provider_model_id, price, reason) VALUES (?, ?, ?, 'revised') RETURNING id`,
		o.model, o.offering, `{"lines":[{"unit":"per_1k_prompt_tokens","amount_micro_usd":310,"currency":"USD"},{"unit":"per_1k_completion_tokens","amount_micro_usd":310,"currency":"USD"}]}`).Scan(&newer).Error)
	require.NoError(t, other.Exec(`UPDATE provider_models SET pricing = ? WHERE id = ?`,
		`{"lines":[{"unit":"per_1k_prompt_tokens","amount_micro_usd":310,"currency":"USD"},{"unit":"per_1k_completion_tokens","amount_micro_usd":310,"currency":"USD"}]}`, o.offering).Error)
	require.NoError(t, other.Commit().Error)

	select {
	case err := <-done:
		require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
		require.Contains(t, err.Error(), "changed since it was read")
	case <-ctx.Done():
		t.Fatal("the removal never finished")
	}
	require.Equal(t, newer, o.openOverride(t))
	require.EqualValues(t, 310, o.promptAmount(t))
}
