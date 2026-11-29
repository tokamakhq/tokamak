package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/domain/billing"
)

var reportNow = time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)

// fakeReportStore answers the read port from memory.
type fakeReportStore struct {
	wallets   []billing.OpsWalletRow
	schedules []billing.FeeScheduleRow
	gotList   billing.WalletListQuery
	gotSince  time.Time
}

func (f *fakeReportStore) OpsReport(_ context.Context, since time.Time) (billing.OpsReport, error) {
	f.gotSince = since
	return billing.OpsReport{
		AsOf: reportNow, Since: since, WalletTotal: 13, FrozenWallets: 1, AutoTopupEnabled: 2,
		WalletsByState: []billing.OpsWalletStateTotals{
			{State: "DISABLED", Count: 12, LedgerBalance: "20.000000000000", OutstandingDebt: "0", ReservedAuthorizations: "0", PurchasedPrincipal: "20.000000000000", LifetimeSettledSpend: "0"},
			{State: "SHADOW", Count: 1, LedgerBalance: "0", OutstandingDebt: "0", ReservedAuthorizations: "0", PurchasedPrincipal: "0", LifetimeSettledSpend: "0"},
		},
		DepositsByStatus:   []billing.OpsDepositStatusTotals{{PaymentStatus: "SUCCEEDED", Count: 2, GrossMinor: 2160, FeeMinor: 160, CreditedPrincipal: "20.000000000000"}},
		DepositsDaily:      []billing.OpsDailyDeposits{{Day: reportNow.Truncate(24 * time.Hour), Count: 2, CreditedPrincipal: "20.000000000000", FeeMinor: 160}},
		InboxByState:       []billing.OpsStateCount{{State: "processed", Count: 9, Amount: "0"}},
		RefundsByState:     nil,
		DisputesByState:    nil,
		ActiveFeeSchedules: 1,
	}, nil
}

func (f *fakeReportStore) ListWalletsForOps(_ context.Context, q billing.WalletListQuery) ([]billing.OpsWalletRow, error) {
	f.gotList = q
	return f.wallets, nil
}

func (f *fakeReportStore) ReadWalletForOps(_ context.Context, subject string) (*billing.OpsWalletRow, error) {
	for i := range f.wallets {
		if f.wallets[i].SubjectID == subject {
			return &f.wallets[i], nil
		}
	}
	return nil, nil
}

func (f *fakeReportStore) ListFeeSchedules(context.Context) ([]billing.FeeScheduleRow, error) {
	return f.schedules, nil
}

func acmeWallet() billing.OpsWalletRow {
	return billing.OpsWalletRow{
		SubjectID: "org_24bb5c1ec00d447a", DisplayName: "Acme", ActivationState: "DISABLED", Version: 2,
		LedgerBalance: "20.000000000000", Available: "16.500000000000", OutstandingDebt: "0.000000000000",
		ReservedAuthorizations: "3.500000000000", ReservedRefunds: "0.000000000000",
		PurchasedPrincipal: "20.000000000000", LifetimeSettledSpend: "0.000000000000",
		AutoTopupEnabled: false, AutoTopupThreshold: "15.000000000000", AutoTopupAmount: "10.000000000000",
		StripeCustomerID: "cus_VCNjEJMUN9AIUd", CreatedAt: reportNow, UpdatedAt: reportNow,
	}
}

func newReportRouter(store *fakeReportStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	ops := &OpsAPI{Report: store, Now: func() time.Time { return reportNow }}
	g := r.Group("/internal/v1/ops")
	g.GET("/report", ops.GetReport)
	g.GET("/wallets", ops.GetWallets)
	g.GET("/wallets/:billingSubjectId", ops.GetWallet)
	g.GET("/fee-schedules", ops.GetFeeSchedules)
	return r
}

func getJSON(t *testing.T, r *gin.Engine, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: body is not JSON: %v\n%s", path, err, rec.Body.String())
		}
	}
	return rec.Code, body
}

// TestOpsReport_ShapeAndBounds pins the report envelope an admin console will
// build on, and that `days` becomes the daily-series bound (default 30).
func TestOpsReport_ShapeAndBounds(t *testing.T) {
	store := &fakeReportStore{}
	r := newReportRouter(store)

	code, body := getJSON(t, r, "/internal/v1/ops/report")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	wallets := body["wallets"].(map[string]any)
	if wallets["total"].(float64) != 13 || wallets["frozen"].(float64) != 1 || wallets["auto_topup_enabled"].(float64) != 2 {
		t.Errorf("wallet totals wrong: %v", wallets)
	}
	byState := wallets["by_activation_state"].([]any)
	if len(byState) != 2 || byState[0].(map[string]any)["activation_state"] != "DISABLED" {
		t.Errorf("by_activation_state: %v", byState)
	}
	deposits := body["deposits"].(map[string]any)
	if deposits["by_payment_status"].([]any)[0].(map[string]any)["gross_minor"].(float64) != 2160 {
		t.Errorf("deposits by status: %v", deposits)
	}
	if body["active_fee_schedules"].(float64) != 1 {
		t.Errorf("active_fee_schedules: %v", body["active_fee_schedules"])
	}
	// Empty queues serialize as [] rather than null, so a client can iterate.
	if _, ok := body["refunds_by_state"].([]any); !ok {
		t.Errorf("refunds_by_state must be an array, got %T", body["refunds_by_state"])
	}
	if want := reportNow.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour); !store.gotSince.Equal(want) {
		t.Errorf("default since = %v, want %v", store.gotSince, want)
	}

	getJSON(t, r, "/internal/v1/ops/report?days=7")
	if want := reportNow.Add(-7 * 24 * time.Hour).Truncate(24 * time.Hour); !store.gotSince.Equal(want) {
		t.Errorf("days=7 since = %v, want %v", store.gotSince, want)
	}
	getJSON(t, r, "/internal/v1/ops/report?days=9999")
	if want := reportNow.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour); !store.gotSince.Equal(want) {
		t.Errorf("out-of-range days must fall back to 30, got since=%v", store.gotSince)
	}
}

// TestOpsWallets_ListFiltersAndAvailable pins that the query string reaches
// the store as a filter, and that `available` is ledger minus holds — the same
// number the customer's own credits endpoint shows.
func TestOpsWallets_ListFiltersAndAvailable(t *testing.T) {
	store := &fakeReportStore{wallets: []billing.OpsWalletRow{acmeWallet()}}
	r := newReportRouter(store)

	code, body := getJSON(t, r, "/internal/v1/ops/wallets?activation_state=disabled&frozen=1&q=men&limit=25")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if store.gotList.ActivationState != "disabled" || !store.gotList.FrozenOnly || store.gotList.Search != "men" || store.gotList.Limit != 25 {
		t.Errorf("filters did not reach the store: %+v", store.gotList)
	}
	list := body["wallets"].([]any)
	if len(list) != 1 || body["count"].(float64) != 1 {
		t.Fatalf("wallets: %v", body)
	}
	w := list[0].(map[string]any)
	if w["display_name"] != "Acme" || w["activation_state"] != "DISABLED" {
		t.Errorf("wallet row: %v", w)
	}
	if got := w["available"]; got != "16.500000000000" {
		t.Errorf("available = %v, want 16.5 (20 ledger minus 3.5 reserved)", got)
	}
	if w["frozen"] != false {
		t.Errorf("frozen should be false without frozen_at")
	}
}

func TestOpsWallet_DetailAnd404(t *testing.T) {
	store := &fakeReportStore{wallets: []billing.OpsWalletRow{acmeWallet()}}
	r := newReportRouter(store)

	code, body := getJSON(t, r, "/internal/v1/ops/wallets/org_24bb5c1ec00d447a")
	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, body)
	}
	if body["wallet"].(map[string]any)["billing_subject_id"] != "org_24bb5c1ec00d447a" {
		t.Errorf("detail: %v", body)
	}
	// No deposit store and no dispute store are wired in this router, so the
	// optional sections are simply absent rather than failing the read.
	if _, present := body["recent_deposits"]; present {
		t.Errorf("recent_deposits must be omitted when no deposit store is wired")
	}

	code, body = getJSON(t, r, "/internal/v1/ops/wallets/org_0000000000000000")
	if code != http.StatusNotFound {
		t.Fatalf("unknown subject: status %d, want 404: %v", code, body)
	}
	if body["error"].(map[string]any)["code"] != "wallet_not_found" {
		t.Errorf("error code: %v", body["error"])
	}
}

func TestOpsFeeSchedules_MarksTheActiveOne(t *testing.T) {
	closed := reportNow.Add(-24 * time.Hour)
	store := &fakeReportStore{schedules: []billing.FeeScheduleRow{
		{ID: "launch-usd-v1", Version: 1, Currency: "USD", AppliesTo: "any", EffectiveFrom: time.Unix(0, 0).UTC(), PercentageRate: "0.055000", MinFeeMinor: 80, MinPrincipalMinor: 500, MaxPrincipalMinor: 2500000, MinorUnitScale: 2, RoundingMode: "half_up"},
		{ID: "pilot-usd-v0", Version: 0, Currency: "USD", AppliesTo: "any", EffectiveFrom: reportNow.Add(-48 * time.Hour), EffectiveTo: &closed, PercentageRate: "0.030000"},
	}}
	r := newReportRouter(store)
	code, body := getJSON(t, r, "/internal/v1/ops/fee-schedules")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	rows := body["fee_schedules"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows: %v", rows)
	}
	first := rows[0].(map[string]any)
	if first["fee_schedule_id"] != "launch-usd-v1" || first["active"] != true || first["percentage_rate"] != "0.055000" {
		t.Errorf("active schedule row: %v", first)
	}
	if rows[1].(map[string]any)["active"] != false {
		t.Errorf("a closed schedule must not be marked active")
	}
}
