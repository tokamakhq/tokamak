package catalog

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
)

// longKey is a routing name longer than a model id (64 characters), which
// the offerings backfill leaves unlinked.
var longKey = "acme/" + strings.Repeat("l", 90)

// longKeyOffering is an active offering of longKey with no model, priced 4
// per prompt and completion token: the key's only route.
type longKeyOffering struct {
	svc *catalogadmin.Service
	db  *gorm.DB
	id  uint
}

func newLongKeyOffering(t *testing.T) longKeyOffering {
	t.Helper()
	svc, repos, db := newCatalogAdmin(t)
	var provider uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_long', 'openai', 'P') RETURNING id`).Scan(&provider).Error)
	pm := &domainmodel.ProviderModel{PublicID: "pmdl_long", ProviderID: provider, Kind: domainmodel.ProviderOpenAI,
		ModelPublicID: longKey, ModelDisplayName: "L", ProviderOriginalModelID: longKey, Active: true, Pricing: textPrice(4)}
	require.NoError(t, repos.Offerings.Create(context.Background(), pm))
	return longKeyOffering{svc: svc, db: db, id: pm.ID}
}

func (o longKeyOffering) row(t *testing.T) (amount int64, source string, legacyCosts int64) {
	t.Helper()
	var r struct {
		Amount int64
		Source string
	}
	require.NoError(t, o.db.Raw(`SELECT (pricing->'lines'->0->>'amount_micro_usd')::bigint AS amount, pricing_source AS source FROM provider_models WHERE id = ?`, o.id).Scan(&r).Error)
	require.NoError(t, o.db.Raw(`SELECT count(*) FROM offering_costs WHERE provider_model_id = ? AND source = 'legacy' AND superseded_at IS NULL AND (price->'lines'->0->>'amount_micro_usd')::bigint = ?`, o.id, r.Amount).Scan(&legacyCosts).Error)
	return r.Amount, r.Source, legacyCosts
}

// An unlinked offering of a routing name too long for a model id stays
// editable: its price is written (manual, with a matching legacy cost
// before cutover); a write over a price other than the one read is the
// stale-version 409; and a prompt-only price that leaves the key's only
// route unbillable is refused.
func TestSetUnlinkedOfferingPriceOnALongKeyPostgres(t *testing.T) {
	o := newLongKeyOffering(t)
	ctx := context.Background()

	pm, err := o.svc.SetUnlinkedOfferingPrice(ctx, "", o.id, textPrice(4), nil, textPrice(6), "reprice")
	require.NoError(t, err)
	require.Nil(t, pm.ModelCatalogID)
	amount, source, costs := o.row(t)
	require.EqualValues(t, 6, amount)
	require.Equal(t, string(domainmodel.PricingSourceManual), source)
	require.EqualValues(t, 1, costs)

	_, err = o.svc.SetUnlinkedOfferingPrice(ctx, "", o.id, textPrice(4), nil, textPrice(8), "stale")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
	require.Contains(t, err.Error(), "changed since it was read")

	promptOnly := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 6, Currency: "USD"}}}
	_, err = o.svc.SetUnlinkedOfferingPrice(ctx, "", o.id, textPrice(6), nil, promptOnly, "prompt only")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
	require.NotContains(t, err.Error(), "changed since it was read")
	amount, _, _ = o.row(t)
	require.EqualValues(t, 6, amount)
}

// The price check runs under the key's offering-row lock: a transaction
// holding that row reprices it (4 to 5) while a write read at 4 waits. Once
// it commits the write reads 5 and is refused as stale, so the other
// administrator's price is not overwritten unseen. A check read before the
// lock would see 4, pass, and overwrite 5.
func TestSetUnlinkedOfferingPriceChecksThePriceUnderTheLockPostgres(t *testing.T) {
	o := newLongKeyOffering(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	other := o.db.WithContext(ctx).Begin()
	require.NoError(t, other.Error)
	defer other.Rollback()
	var locked []uint
	require.NoError(t, other.Raw(`SELECT id FROM provider_models WHERE id = ? FOR UPDATE`, o.id).Scan(&locked).Error)
	require.Len(t, locked, 1)
	var pid int64
	require.NoError(t, other.Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error)

	done := make(chan error, 1)
	go func() {
		_, err := o.svc.SetUnlinkedOfferingPrice(ctx, "", o.id, textPrice(4), nil, textPrice(9), "reprice")
		done <- err
	}()
	waitBlockedBy(t, ctx, o.db, pid, done, "the unlinked offering's price write")

	require.NoError(t, other.Exec(`UPDATE provider_models SET pricing = ? WHERE id = ?`,
		`{"lines":[{"unit":"per_1k_prompt_tokens","amount_micro_usd":5,"currency":"USD"},{"unit":"per_1k_completion_tokens","amount_micro_usd":5,"currency":"USD"}]}`, o.id).Error)
	require.NoError(t, other.Commit().Error)
	select {
	case err := <-done:
		require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
		require.Contains(t, err.Error(), "changed since it was read")
	case <-ctx.Done():
		t.Fatal("the price write never finished")
	}
	amount, _, _ := o.row(t)
	require.EqualValues(t, 5, amount)
}
