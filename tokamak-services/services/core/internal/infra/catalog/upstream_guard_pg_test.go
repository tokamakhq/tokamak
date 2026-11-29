package catalog

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
)

// The pricing script read offering "o" forwarding upstream id o and priced
// it from that model; an administrator's remap (the model lock, then the
// offering's upstream id, as MapDiscovered takes them) commits while the
// script's override waits on the model lock. Under the lock the override
// finds the offering forwarding o-remapped, not the o it was priced for, and
// is refused 409 with nothing written: the override 300 stays open and the
// offering keeps billing 300. Unconditional, the write landed on the
// remapped offering.
func TestOverrideConditionalOnTheUpstreamIDRefusesARemapCommittedWhileItWaitedPostgres(t *testing.T) {
	o := newOverriddenOffering(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	remap := o.db.WithContext(ctx).Begin()
	require.NoError(t, remap.Error)
	defer remap.Rollback()
	require.NoError(t, remap.Exec(`SELECT id FROM model_catalogs WHERE id = ? FOR UPDATE`, o.model).Error)
	require.NoError(t, remap.Exec(`UPDATE provider_models SET provider_original_model_id = 'o-remapped' WHERE id = ?`, o.offering).Error)
	var pid int64
	require.NoError(t, remap.Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error)

	read := "o"
	done := make(chan error, 1)
	go func() {
		_, err := o.svc.AppendSellPriceIfOpen(ctx, "", o.model, &o.offering, &o.override, &read, textPrice(999), "sync-model-pricing: test")
		done <- err
	}()
	waitBlockedBy(t, ctx, o.db, pid, done, "the script's override")
	require.NoError(t, remap.Commit().Error)

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal("the override never finished")
	}
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
	require.True(t, strings.Contains(err.Error(), `now forwards to upstream model "o-remapped"`), "got %v", err)
	require.Equal(t, o.override, o.openOverride(t), "the override read stays open")
	require.EqualValues(t, 300, o.promptAmount(t), "the remapped offering keeps its price")

	current := "o-remapped"
	_, err = o.svc.AppendSellPriceIfOpen(context.Background(), "", o.model, &o.offering, &o.override, &current, textPrice(999), "sync-model-pricing: test")
	require.NoError(t, err)
	require.EqualValues(t, 999, o.promptAmount(t))
}
