package passthrough

import (
	"errors"
	"net/http"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/inference"
)

func TestForwardPreservesStreamAndFailureOrganization(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "transport_failure"}[failed], func(t *testing.T) {
			repo := &capturingTokenRepo{}
			tracking := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
			tracking.Start()
			defer tracking.Stop()
			c, _ := newCtx(`{"model":"m","stream":true}`, true)
			fwd := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: true, PromptTokens: 10}}
			if failed {
				fwd.returnErr = errors.New("upstream unavailable")
			}
			org := uint(7)
			handled, err := Forward(c.Request.Context(), c, fwd, passthroughProvider(true), "/v1/messages",
				func(status int, usage *inference.PassthroughUsage, ids UsageIdentity) bool {
					return RecordUsage(c, tracking, nil, 42, "m", "p", status, usage, ids)
				}, Admission{OrganizationID: &org})
			require.True(t, handled)
			if failed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			tracking.Stop()
			rows := repo.snapshot()
			require.Len(t, rows, 1)
			require.True(t, rows[0].Stream)
			require.NotNil(t, rows[0].OrganizationID)
			require.EqualValues(t, org, *rows[0].OrganizationID)
			require.NotNil(t, rows[0].CredentialSource)
		})
	}
}
