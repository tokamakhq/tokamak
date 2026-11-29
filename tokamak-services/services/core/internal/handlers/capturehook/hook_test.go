package capturehook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/capture"
)

type hookRepo struct {
	capture.Repository
	settings capture.Settings
}

func (r hookRepo) GetSettings(context.Context, uint) (capture.Settings, error) {
	return r.settings, nil
}
func (hookRepo) GetDestination(context.Context, uint) (capture.Destination, error) {
	return capture.Destination{}, capture.ErrNotFound
}

type featureOn struct{}

func (featureOn) FeatureEnabled(context.Context, uint, string) (bool, error) { return true, nil }

// begin runs Begin for one request of a principal, with the given headers, in
// an organization that records everything.
func begin(t *testing.T, p contract.Principal, headers map[string]string) *Pending {
	t.Helper()
	s := capture.DefaultSettings(5)
	s.Mode = capture.ModeFull
	svc := capture.NewService(capture.Config{Enabled: true}, hookRepo{settings: s}, featureOn{}, nil, nil, zerolog.Nop())
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	c.Set(serviceKey, svc)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: p})
	pending := Begin(c, 5)
	t.Cleanup(pending.Release)
	return pending
}

// An agent's capture ceiling is enforced on the request path, after the
// organization's policy and the member header, so nothing the client sends
// can raise it.
func TestBeginAppliesAgentCaptureCap(t *testing.T) {
	const sa = "sa_0123456789abcdef0123"
	person := contract.Principal{ID: 1, OrgID: 5, Type: contract.PrincipalAPIKey}
	agent := func(cap string) contract.Principal {
		return contract.Principal{ID: 2, OrgID: 5, Type: contract.PrincipalAPIKey, ServiceAccountID: sa, CaptureCap: cap}
	}

	p := begin(t, person, nil)
	require.NotNil(t, p, "the organization records full")
	require.Equal(t, capture.ModeFull, p.decision.Mode)

	require.Equal(t, capture.ModeFull, begin(t, agent(""), nil).decision.Mode, "inherit follows the organization")

	require.Nil(t, begin(t, agent("off"), nil), "an agent set to off is not recorded")
	require.Nil(t, begin(t, agent("off"), map[string]string{
		capture.MemberChoiceHeader: "metadata", "X-Tokamak-Tag": "task:keep-me",
	}), "no header or tag raises an agent's off")

	m := begin(t, agent("metadata_only"), nil)
	require.NotNil(t, m)
	require.Equal(t, capture.ModeMetadataOnly, m.decision.Mode)
	require.True(t, m.decision.ContentOmitted)
	require.Zero(t, m.CaptureBytes(), "metadata only keeps no response body")

	require.Nil(t, begin(t, agent("paranoid"), nil), "an unreadable ceiling fails closed")

	// A cap without the agent beside it is not an agent's cap.
	stray := person
	stray.CaptureCap = "off"
	require.NotNil(t, begin(t, stray, nil))
}
