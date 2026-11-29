package billingadmission_test

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"testing"
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
)

func TestDispatchPersistsEvidenceAfterClientCancellation(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed", true: "failed"}[failed], func(t *testing.T) {
			h := newHarness(billingattempt.ModeEnforced)
			h.uow.respectCancellation = true
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dec, err := h.coord.Admit(ctx, h.admitRequest())
			require.NoError(t, err)
			err = h.coord.Dispatch(ctx, dec, testPlan(), func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
				cancel()
				if failed {
					return billingadmission.ProviderContact{}, context.Canceled
				}
				return billingadmission.ProviderContact{ProviderKey: "anthropic", RequestID: ptr("request-completed")}, nil
			})
			if failed {
				require.True(t, errors.Is(err, context.Canceled))
				require.Equal(t, billingcontract.AttemptUncertain, dec.Attempt.State)
			} else {
				require.NoError(t, err)
				require.Equal(t, billingcontract.AttemptProviderAccepted, dec.Attempt.State)
			}
		})
	}
}
