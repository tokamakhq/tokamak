package captureadmin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/capture"
)

func callAs(h gin.HandlerFunc, p *contract.Principal) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	if p != nil {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: *p})
	}
	h(c)
	return w
}

func TestSelfRoutesRefuseAgentsServicesAndInferenceKeys(t *testing.T) {
	repo := &handlerRepo{records: map[string]capture.IndexRow{}}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, handlerFactory{&handlerStore{}}, handlerCipher{}, zerolog.Nop()), nil, nil)
	routes := map[string]gin.HandlerFunc{
		"summary": h.SelfSummary, "preview": h.SelfPreviewExport, "create": h.SelfCreateExport,
		"list": h.SelfExports, "read": h.SelfExport,
	}
	refused := map[string]*contract.Principal{
		"no principal":    nil,
		"no organization": {ID: 42, Type: contract.PrincipalUser},
		"service":         {ID: 42, OrgID: 9, Type: contract.PrincipalService},
		"agent key":       {ID: 42, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "k1", KeyClass: contract.KeyClassManagement, ServiceAccountID: "sa_1"},
		"inference key":   {ID: 42, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "k2", KeyClass: contract.KeyClassInference},
		"unclassed key":   {ID: 42, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "k3"},
		"unknown type":    {ID: 42, OrgID: 9, Type: contract.PrincipalUnknown},
		"empty type":      {ID: 42, OrgID: 9},
	}
	for who, p := range refused {
		for route, handle := range routes {
			w := callAs(handle, p)
			require.Equal(t, http.StatusForbidden, w.Code, "%s on %s", who, route)
		}
	}
	// A signed-in member passes the caller check; this repository cannot
	// confirm membership, so the service still refuses (fails closed).
	w := callAs(h.SelfExports, &contract.Principal{ID: 42, OrgID: 9, Type: contract.PrincipalUser})
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), "not_a_member")
	w = callAs(h.SelfExports, &contract.Principal{ID: 42, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "k4", KeyClass: contract.KeyClassManagement})
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), "not_a_member", "a member's management key passes the caller check")
}
