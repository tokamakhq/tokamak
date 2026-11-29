package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"tokamak/contract"
	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/notificationwebhook"
	"tokamak/core/internal/infra/claudepool"
	"tokamak/core/internal/infra/notifywebhook"
)

type webhookSettingsRepo struct {
	notificationwebhook.Repository
	saved notificationwebhook.Settings
	reads []uint
}

func (repo *webhookSettingsRepo) Get(_ context.Context, orgID uint) (notificationwebhook.Settings, error) {
	repo.reads = append(repo.reads, orgID)
	return notificationwebhook.Settings{OrganizationID: orgID}, nil
}
func (repo *webhookSettingsRepo) Save(_ context.Context, settings notificationwebhook.Settings) error {
	repo.saved = settings
	return nil
}
func (*webhookSettingsRepo) Claim(context.Context, time.Time) ([]notificationwebhook.Job, error) {
	return nil, nil
}
func (*webhookSettingsRepo) Finish(context.Context, notificationwebhook.Job, string, string, time.Time) error {
	return nil
}

func TestBudgetWebhookPinsScopeAndNeverReturnsSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cipher, err := claudepool.NewCipher(claudepool.KeyConfig{Current: strings.Repeat("synthetic", 8), CurrentID: "test"})
	require.NoError(t, err)
	secret := strings.Repeat("synthetic-signing", 3)
	valid, _ := json.Marshal(notificationwebhook.Input{URL: "https://example.com/events", Secret: secret, Enabled: true})
	for _, scenario := range []struct {
		name, method, query, body string
		org                       int64
		status                    int
	}{
		{"read active", "GET", "?organization_id=99", "", 42, 200},
		{"save active", "PUT", "?organization_id=99", string(valid), 42, 200},
		{"no org", "GET", "?organization_id=99", "", 0, 403},
		{"late org", "PUT", "?expected_organization_id=99", string(valid), 42, 409},
		{"body scope denied", "PUT", "", `{"organization_id":99}`, 42, 400},
		{"trailing JSON", "PUT", "", string(valid) + `{}`, 42, 400},
		{"missing fields", "PUT", "", `{}`, 42, 400},
		{"oversized", "PUT", "", string(valid) + strings.Repeat(" ", 4097), 42, 400},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			repo := &webhookSettingsRepo{}
			handler := &UsageHandler{budgetAlerts: &budgetalerts.Service{Webhooks: notificationwebhook.New(repo, cipher, notifywebhook.New())}}
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(scenario.method, "/v1/admin/active-org/usage-limits/webhook"+scenario.query, strings.NewReader(scenario.body))
			ctx.Request.Header.Set("X-Tokamak-Organization-ID", "99")
			contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: scenario.org}})
			handler.BudgetWebhook(ctx)
			require.Equal(t, scenario.status, recorder.Code, recorder.Body.String())
			require.NotContains(t, recorder.Body.String(), secret)
			require.NotContains(t, recorder.Body.String(), "ciphertext")
			if scenario.status == http.StatusOK {
				if scenario.method == http.MethodPut {
					require.EqualValues(t, 42, repo.saved.OrganizationID)
				} else {
					require.Equal(t, []uint{42}, repo.reads)
				}
			} else {
				require.Zero(t, repo.saved.OrganizationID)
				require.Empty(t, repo.reads)
			}
		})
	}
}

func TestBudgetWebhookRejectsInferenceKeysBeforeReadingSettings(t *testing.T) {
	for _, keyClass := range []contract.KeyClass{contract.KeyClassInference, ""} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/active-org/usage-limits/webhook", nil)
		contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 42, APIKeyID: "synthetic-key", KeyClass: keyClass}})
		(&UsageHandler{}).BudgetWebhook(ctx)
		require.Equal(t, http.StatusForbidden, recorder.Code)
	}
}
