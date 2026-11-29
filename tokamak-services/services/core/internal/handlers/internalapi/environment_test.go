package internalapi

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"tokamak/contract"
	"tokamak/contract/configenv"
	"tokamak/core/internal/domain/adminconfig"
)

type environmentRepository struct {
	adminconfig.Repository
	saved []configenv.Report
}

func (repository *environmentRepository) SaveEnvironmentReport(_ context.Context, report configenv.Report) error {
	repository.saved = append(repository.saved, report)
	return nil
}
func (*environmentRepository) ListEnvironmentReports(context.Context, string) ([]adminconfig.ObservedReport, error) {
	return nil, nil
}

func TestGatewayEnvironmentIngestionRejectsSpoofingAndRedacts(t *testing.T) {
	t.Setenv("TOKAMAK_ENVIRONMENT", "dev")
	t.Setenv("TOKAMAK_CORE_DB_DSN", "synthetic-dsn")
	t.Setenv(configenv.SettingsProfile, "")
	if err := configenv.Configure("core"); err != nil {
		t.Fatal(err)
	}
	repository := &environmentRepository{}
	handler := &Handler{runtimeConfig: adminconfig.NewService(repository)}
	secret := "secret-not-for-storage"
	report := configenv.Report{Service: "gateway", Environment: "dev", Pod: "gateway-1", Rows: []configenv.ReportRow{
		{Name: "TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY", State: "set", Source: "deployment", Value: &secret},
	}}
	for _, test := range []struct {
		principal contract.Principal
		owner     string
		status    int
	}{
		{contract.Principal{Type: contract.PrincipalUser}, "gateway", http.StatusForbidden},
		{contract.Principal{Type: contract.PrincipalService, Email: "other@example.invalid"}, "gateway", http.StatusForbidden},
		{contract.Principal{Type: contract.PrincipalService, Email: "tokamak-gateway@corp.test"}, "auth", http.StatusBadRequest},
		{contract.Principal{Type: contract.PrincipalService, Email: "tokamak-gateway@corp.test"}, "gateway", http.StatusNoContent},
	} {
		report.Service = test.owner
		raw, _ := json.Marshal(report)
		router := gin.New()
		router.POST("/report", func(ctx *gin.Context) {
			contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: test.principal, Permission: contract.PurposeCoreAccess})
			handler.EnvironmentReport(ctx)
		})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/report", strings.NewReader(string(raw))))
		if response.Code != test.status {
			t.Fatalf("status %d, want %d", response.Code, test.status)
		}
	}
	if len(repository.saved) != 1 || repository.saved[0].Rows[0].Value != nil {
		t.Fatal("secret persisted or invalid report accepted")
	}
}
