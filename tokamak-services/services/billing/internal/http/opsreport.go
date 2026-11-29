package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/domain/billing"
)

// The operator READ surface: the book at a glance, the wallets, one wallet in
// full, and the fee schedules. Mounted only when OpsAPI.Report is wired
// (presence gates mounting, like every other optional port here). Everything
// is GET; the verbs that change the ledger live in ops.go and keep their audit
// rules.

// opsWalletResponse is the wire shape of one wallet for an operator.
type opsWalletResponse struct {
	SubjectID   string `json:"billing_subject_id"`
	DisplayName string `json:"display_name"`
	IsPersonal  bool   `json:"is_personal"`

	ActivationState       string     `json:"activation_state"`
	ActivationEffectiveAt *time.Time `json:"activation_effective_at,omitempty"`
	Frozen                bool       `json:"frozen"`
	FrozenAt              *time.Time `json:"frozen_at,omitempty"`
	FrozenReason          string     `json:"frozen_reason,omitempty"`
	Version               int64      `json:"version"`

	LedgerBalance          string `json:"ledger_balance"`
	Available              string `json:"available"`
	OutstandingDebt        string `json:"outstanding_debt"`
	ReservedAuthorizations string `json:"reserved_authorizations"`
	ReservedRefunds        string `json:"reserved_refunds"`
	PurchasedPrincipal     string `json:"purchased_principal"`
	LifetimeSettledSpend   string `json:"lifetime_settled_spend"`

	AutoTopupEnabled   bool   `json:"auto_topup_enabled"`
	AutoTopupThreshold string `json:"auto_topup_threshold"`
	AutoTopupAmount    string `json:"auto_topup_amount"`
	// StripeCustomerID is the historical alias (the mirror column) kept until
	// the contract release (plan §7); ProviderCustomers is one bound customer id
	// per provider (MP-2), filled by the wallet read when the store can list them.
	StripeCustomerID  string            `json:"stripe_customer_id,omitempty"`
	ProviderCustomers map[string]string `json:"provider_customers,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func opsWalletToDTO(w billing.OpsWalletRow) opsWalletResponse {
	return opsWalletResponse{
		SubjectID: w.SubjectID, DisplayName: w.DisplayName, IsPersonal: w.IsPersonal,
		ActivationState: w.ActivationState, ActivationEffectiveAt: w.ActivationEffectiveAt,
		Frozen: w.FrozenAt != nil, FrozenAt: w.FrozenAt, FrozenReason: w.FrozenReason, Version: w.Version,
		LedgerBalance: w.LedgerBalance, Available: w.Available,
		OutstandingDebt: w.OutstandingDebt, ReservedAuthorizations: w.ReservedAuthorizations,
		ReservedRefunds: w.ReservedRefunds, PurchasedPrincipal: w.PurchasedPrincipal,
		LifetimeSettledSpend: w.LifetimeSettledSpend,
		AutoTopupEnabled:     w.AutoTopupEnabled, AutoTopupThreshold: w.AutoTopupThreshold,
		AutoTopupAmount: w.AutoTopupAmount, StripeCustomerID: w.StripeCustomerID,
		CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt,
	}
}

type opsWalletStateTotalsResponse struct {
	State                  string `json:"activation_state"`
	Count                  int64  `json:"count"`
	LedgerBalance          string `json:"ledger_balance"`
	OutstandingDebt        string `json:"outstanding_debt"`
	ReservedAuthorizations string `json:"reserved_authorizations"`
	PurchasedPrincipal     string `json:"purchased_principal"`
	LifetimeSettledSpend   string `json:"lifetime_settled_spend"`
}

type opsDepositStatusTotalsResponse struct {
	PaymentStatus     string `json:"payment_status"`
	Count             int64  `json:"count"`
	GrossMinor        int64  `json:"gross_minor"`
	FeeMinor          int64  `json:"fee_minor"`
	CreditedPrincipal string `json:"credited_principal"`
}

type opsDailyDepositsResponse struct {
	Day               time.Time `json:"day"`
	Count             int64     `json:"count"`
	CreditedPrincipal string    `json:"credited_principal"`
	FeeMinor          int64     `json:"fee_minor"`
}

type opsStateCountResponse struct {
	State  string `json:"state"`
	Count  int64  `json:"count"`
	Amount string `json:"amount,omitempty"`
}

type opsReportResponse struct {
	AsOf  time.Time `json:"as_of"`
	Since time.Time `json:"since"`

	Wallets struct {
		Total            int64                          `json:"total"`
		Frozen           int64                          `json:"frozen"`
		AutoTopupEnabled int64                          `json:"auto_topup_enabled"`
		ByState          []opsWalletStateTotalsResponse `json:"by_activation_state"`
	} `json:"wallets"`

	Deposits struct {
		ByStatus []opsDepositStatusTotalsResponse `json:"by_payment_status"`
		Daily    []opsDailyDepositsResponse       `json:"credited_daily"`
	} `json:"deposits"`

	Inbox    []opsStateCountResponse `json:"inbox_by_state"`
	Refunds  []opsStateCountResponse `json:"refunds_by_state"`
	Disputes []opsStateCountResponse `json:"disputes_by_state"`

	ActiveFeeSchedules int64 `json:"active_fee_schedules"`
}

func opsReportToDTO(r billing.OpsReport) opsReportResponse {
	out := opsReportResponse{AsOf: r.AsOf, Since: r.Since, ActiveFeeSchedules: r.ActiveFeeSchedules}
	out.Wallets.Total = r.WalletTotal
	out.Wallets.Frozen = r.FrozenWallets
	out.Wallets.AutoTopupEnabled = r.AutoTopupEnabled
	out.Wallets.ByState = make([]opsWalletStateTotalsResponse, 0, len(r.WalletsByState))
	for _, t := range r.WalletsByState {
		out.Wallets.ByState = append(out.Wallets.ByState, opsWalletStateTotalsResponse{
			State: t.State, Count: t.Count, LedgerBalance: t.LedgerBalance, OutstandingDebt: t.OutstandingDebt,
			ReservedAuthorizations: t.ReservedAuthorizations, PurchasedPrincipal: t.PurchasedPrincipal,
			LifetimeSettledSpend: t.LifetimeSettledSpend,
		})
	}
	out.Deposits.ByStatus = make([]opsDepositStatusTotalsResponse, 0, len(r.DepositsByStatus))
	for _, t := range r.DepositsByStatus {
		out.Deposits.ByStatus = append(out.Deposits.ByStatus, opsDepositStatusTotalsResponse{
			PaymentStatus: t.PaymentStatus, Count: t.Count, GrossMinor: t.GrossMinor, FeeMinor: t.FeeMinor,
			CreditedPrincipal: t.CreditedPrincipal,
		})
	}
	out.Deposits.Daily = make([]opsDailyDepositsResponse, 0, len(r.DepositsDaily))
	for _, d := range r.DepositsDaily {
		out.Deposits.Daily = append(out.Deposits.Daily, opsDailyDepositsResponse{
			Day: d.Day, Count: d.Count, CreditedPrincipal: d.CreditedPrincipal, FeeMinor: d.FeeMinor,
		})
	}
	out.Inbox = stateCountsToDTO(r.InboxByState)
	out.Refunds = stateCountsToDTO(r.RefundsByState)
	out.Disputes = stateCountsToDTO(r.DisputesByState)
	return out
}

// stateCountsToDTO passes amounts through as the store reports them: a money
// state carries its sum (a genuine zero included), a state with no money — the
// inbox — carries an empty string. Nothing is blanked here; the distinction is
// the store's, made where the query knows which table it read.
// boolQuery reads a flag: 1, true, yes (any case) are true; 0, false, no and
// absent are false; anything else is false too rather than a surprise inverse.
func boolQuery(c *gin.Context, name string) bool {
	switch strings.ToLower(strings.TrimSpace(c.Query(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func stateCountsToDTO(in []billing.OpsStateCount) []opsStateCountResponse {
	out := make([]opsStateCountResponse, 0, len(in))
	for _, c := range in {
		out = append(out, opsStateCountResponse{State: c.State, Count: c.Count, Amount: c.Amount})
	}
	return out
}

type feeScheduleRowResponse struct {
	ID                string     `json:"fee_schedule_id"`
	Version           int        `json:"version"`
	Currency          string     `json:"currency"`
	AppliesTo         string     `json:"applies_to"`
	EffectiveFrom     time.Time  `json:"effective_from"`
	EffectiveTo       *time.Time `json:"effective_to,omitempty"`
	Active            bool       `json:"active"`
	PercentageRate    string     `json:"percentage_rate"`
	MinFeeMinor       int64      `json:"min_fee_minor"`
	MinPrincipalMinor int64      `json:"min_principal_minor"`
	MaxPrincipalMinor int64      `json:"max_principal_minor"`
	MinorUnitScale    int        `json:"minor_unit_scale"`
	RoundingMode      string     `json:"rounding_mode"`
	CollectsTax       bool       `json:"collects_tax"`
	Notes             string     `json:"notes,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

func feeScheduleToDTO(f billing.FeeScheduleRow, now time.Time) feeScheduleRowResponse {
	active := !f.EffectiveFrom.After(now) && (f.EffectiveTo == nil || f.EffectiveTo.After(now))
	return feeScheduleRowResponse{
		ID: f.ID, Version: f.Version, Currency: f.Currency, AppliesTo: f.AppliesTo,
		EffectiveFrom: f.EffectiveFrom, EffectiveTo: f.EffectiveTo, Active: active,
		PercentageRate: f.PercentageRate, MinFeeMinor: f.MinFeeMinor,
		MinPrincipalMinor: f.MinPrincipalMinor, MaxPrincipalMinor: f.MaxPrincipalMinor,
		MinorUnitScale: f.MinorUnitScale, RoundingMode: f.RoundingMode, CollectsTax: f.CollectsTax,
		Notes: f.Notes, CreatedAt: f.CreatedAt,
	}
}

// GetReport is GET /internal/v1/ops/report. `days` bounds the daily deposit
// series (default 30, max 365); the totals are all-time.
func (o *OpsAPI) GetReport(c *gin.Context) {
	now := o.now()
	days := intQuery(c, "days", 30)
	if days <= 0 || days > 365 {
		days = 30
	}
	since := now.Add(-time.Duration(days) * 24 * time.Hour).Truncate(24 * time.Hour)
	rep, err := o.Report.OpsReport(c.Request.Context(), since)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, opsReportToDTO(rep))
}

// GetWallets is GET /internal/v1/ops/wallets?activation_state=&frozen=1&q=&limit=.
// frozen is a boolean: 1/true/yes select only frozen wallets; 0/false/no or
// absent mean all wallets. limit is clamped to billing.MaxWalletListLimit.
func (o *OpsAPI) GetWallets(c *gin.Context) {
	now := o.now()
	q := billing.WalletListQuery{
		ActivationState: c.Query("activation_state"),
		FrozenOnly:      boolQuery(c, "frozen"),
		Search:          c.Query("q"),
		Limit:           intQuery(c, "limit", billing.DefaultWalletListLimit),
	}
	if q.Limit > billing.MaxWalletListLimit {
		q.Limit = billing.MaxWalletListLimit
	}
	rows, err := o.Report.ListWalletsForOps(c.Request.Context(), q)
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]opsWalletResponse, 0, len(rows))
	for _, w := range rows {
		out = append(out, opsWalletToDTO(w))
	}
	c.JSON(http.StatusOK, gin.H{"wallets": out, "count": len(out), "as_of": now})
}

// GetWallet is GET /internal/v1/ops/wallets/:billingSubjectId — one wallet with
// its recent deposits and any active freeze holds, so an operator reading a
// customer's state has the whole picture on one screen.
func (o *OpsAPI) GetWallet(c *gin.Context) {
	now := o.now()
	subject := strings.TrimSpace(c.Param("billingSubjectId"))
	w, err := o.Report.ReadWalletForOps(c.Request.Context(), subject)
	if err != nil {
		writeError(c, err)
		return
	}
	if w == nil {
		writeError(c, &billing.ProtocolError{
			Code: "wallet_not_found", Status: http.StatusNotFound,
			Message: "no wallet exists for billing subject " + subject,
		})
		return
	}
	wallet := opsWalletToDTO(*w)
	if reader, ok := o.Report.(providerCustomerReader); ok {
		customers, cerr := reader.ReadProviderCustomers(c.Request.Context(), subject)
		if cerr != nil {
			writeError(c, cerr)
			return
		}
		if len(customers) > 0 {
			wallet.ProviderCustomers = map[string]string{}
			for p, id := range customers {
				wallet.ProviderCustomers[string(p)] = id
			}
		}
	}
	resp := gin.H{"wallet": wallet, "as_of": now}
	if o.Store != nil {
		deps, err := o.Store.ListDepositsBySubject(c.Request.Context(), billing.DepositHistoryQuery{SubjectID: subject, Limit: 20})
		if err != nil {
			writeError(c, err)
			return
		}
		dtos := make([]opsDepositResponse, 0, len(deps))
		for _, d := range deps {
			dtos = append(dtos, opsDepositToDTO(d, now))
		}
		resp["recent_deposits"] = dtos
	}
	if o.Disputes != nil {
		holds, err := o.Disputes.ListFreezeHolds(c.Request.Context(), subject, true)
		if err != nil {
			writeError(c, err)
			return
		}
		hd := make([]opsFreezeHoldResponse, 0, len(holds))
		for _, h := range holds {
			hd = append(hd, opsFreezeHoldToDTO(h, now))
		}
		resp["freeze_holds"] = hd
	}
	c.JSON(http.StatusOK, resp)
}

// GetFeeSchedules is GET /internal/v1/ops/fee-schedules. Read-only: the table
// is guarded by immutability and no-overlap triggers, and a successor is a
// data change finance makes, not a verb this surface offers.
func (o *OpsAPI) GetFeeSchedules(c *gin.Context) {
	now := o.now()
	rows, err := o.Report.ListFeeSchedules(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]feeScheduleRowResponse, 0, len(rows))
	for _, f := range rows {
		out = append(out, feeScheduleToDTO(f, now))
	}
	c.JSON(http.StatusOK, gin.H{"fee_schedules": out, "count": len(out), "as_of": now})
}

// providerCustomerReader is the optional store surface listing a wallet's bound
// provider customers (wallet_provider_customers), one per provider.
type providerCustomerReader interface {
	ReadProviderCustomers(ctx context.Context, subjectID string) (map[billing.ProviderName]string, error)
}
