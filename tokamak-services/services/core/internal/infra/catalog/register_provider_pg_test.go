package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	handlermodels "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/inference"
	requestmodels "tokamak/core/internal/requests/models"
)

// RegisterProvider, through the admin handler, syncs the new provider's
// listing: with no auto_enable_new_models the offering it discovers arrives
// inactive (the default), and an explicit true or false is honoured.
func TestRegisterProviderAutoEnableThroughTheHandlerPostgres(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name       string
		autoEnable *bool
		wantActive bool
	}{
		{"unset", nil, false},
		{"explicit true", &on, true},
		{"explicit false", &off, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, db := newCatalogAdmin(t)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"acme-reg","object":"model"}]}`))
			}))
			defer upstream.Close()

			tdb := transaction.NewDatabase(db)
			offerings := modelrepo.NewProviderModelGormRepository(tdb)
			catalogs := modelrepo.NewModelCatalogGormRepository(tdb)
			pms := domainmodel.NewProviderModelService(offerings, catalogs)
			providers := domainmodel.NewProviderService(modelrepo.NewProviderGormRepository(tdb), pms, domainmodel.NewModelCatalogService(catalogs), nil)
			handler := handlermodels.NewProviderHandler(providers, pms, nil, inference.NewInferenceProvider(nil))

			ctx := context.Background()
			res, err := handler.RegisterProvider(requestmodels.AddProviderRequest{
				Name: fmt.Sprintf("Reg %s", tc.name), Vendor: "custom", BaseURL: upstream.URL + "/v1",
				AutoEnableNewModels: tc.autoEnable,
			}, ctx)
			require.NoError(t, err)
			require.NotNil(t, res)

			var active []bool
			require.NoError(t, db.Raw(`SELECT active FROM provider_models WHERE provider_original_model_id = 'acme-reg' AND deleted_at IS NULL`).Scan(&active).Error)
			require.Len(t, active, 1, "the registration synced no offering for the listed model")
			require.Equal(t, tc.wantActive, active[0], "auto_enable_new_models %v", tc.autoEnable)
		})
	}
}
