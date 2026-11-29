package billing

import (
	"context"
	"time"
)

// The operator READ surface.
//
// Every ops verb this service had was a queue: stuck inbox events, nonterminal
// deposits, refund orders, disputes. An operator standing up billing for a
// platform has a prior question — what is the state of the whole book — and
// had no way to ask it short of a psql session on the ledger. These types are
// the answer: cross-tenant totals, a wallet listing, one wallet in full, and
// the fee schedules as they stand. All of it is read-only; the ledger is
// mutated only through the verbs that already exist.
//
// Amounts are carried as decimal strings, exactly as the customer credits
// endpoint carries them, so a consumer never learns a float.

// OpsWalletRow is one wallet as an operator sees it: the subject's display
// name beside the balances, the activation and freeze state, and the auto
// top-up policy.
type OpsWalletRow struct {
	SubjectID   string
	DisplayName string
	IsPersonal  bool

	ActivationState       string
	ActivationEffectiveAt *time.Time
	FrozenAt              *time.Time
	FrozenReason          string
	Version               int64

	LedgerBalance string
	// Available is ledger balance minus every hold, computed by the database in
	// exact numeric arithmetic so it is the same figure the customer's own
	// credits endpoint shows.
	Available              string
	OutstandingDebt        string
	ReservedAuthorizations string
	ReservedRefunds        string
	PurchasedPrincipal     string
	LifetimeSettledSpend   string

	AutoTopupEnabled   bool
	AutoTopupThreshold string
	AutoTopupAmount    string
	StripeCustomerID   string

	CreatedAt time.Time
	UpdatedAt time.Time
}

// WalletListQuery narrows the wallet listing. Zero values mean "no filter";
// Limit 0 means the store's default.
type WalletListQuery struct {
	// ActivationState keeps only wallets in this state (DISABLED, SHADOW, …).
	ActivationState string
	// FrozenOnly keeps only wallets with an active freeze.
	FrozenOnly bool
	// Search matches the subject id or display name, case-insensitively.
	Search string
	Limit  int
}

// The listing's page bounds, shared by the HTTP layer and the store so the
// advertised ceiling and the enforced one are the same number.
const (
	DefaultWalletListLimit = 100
	MaxWalletListLimit     = 500
)

// OpsWalletStateTotals is one row of the wallets-by-activation-state table.
type OpsWalletStateTotals struct {
	State                  string
	Count                  int64
	LedgerBalance          string
	OutstandingDebt        string
	ReservedAuthorizations string
	PurchasedPrincipal     string
	LifetimeSettledSpend   string
}

// OpsDepositStatusTotals is one row of the deposits-by-payment-status table.
// Gross and fee are in minor units because that is how they were quoted;
// credited principal is the ledger's decimal.
type OpsDepositStatusTotals struct {
	PaymentStatus     string
	Count             int64
	GrossMinor        int64
	FeeMinor          int64
	CreditedPrincipal string
}

// OpsDailyDeposits is one day of credited deposits.
type OpsDailyDeposits struct {
	Day               time.Time
	Count             int64
	CreditedPrincipal string
	FeeMinor          int64
}

// OpsStateCount is a (state, count, amount) row for the queues.
type OpsStateCount struct {
	State  string
	Count  int64
	Amount string
}

// OpsReport is the whole book at one instant.
type OpsReport struct {
	AsOf time.Time
	// Since bounds the daily series; the totals are all-time.
	Since time.Time

	WalletTotal      int64
	WalletsByState   []OpsWalletStateTotals
	FrozenWallets    int64
	AutoTopupEnabled int64

	DepositsByStatus []OpsDepositStatusTotals
	DepositsDaily    []OpsDailyDeposits

	InboxByState    []OpsStateCount
	RefundsByState  []OpsStateCount
	DisputesByState []OpsStateCount

	ActiveFeeSchedules int64
}

// FeeScheduleRow is a fee schedule as stored, rate carried as text so the
// exact rational survives the wire.
type FeeScheduleRow struct {
	ID                string
	Version           int
	Currency          string
	AppliesTo         string
	EffectiveFrom     time.Time
	EffectiveTo       *time.Time
	PercentageRate    string
	MinFeeMinor       int64
	MinPrincipalMinor int64
	MaxPrincipalMinor int64
	MinorUnitScale    int
	RoundingMode      string
	CollectsTax       bool
	Notes             string
	CreatedAt         time.Time
}

// OpsReportStore is the read port behind the operator surface. Nil in the
// HTTP wiring leaves the routes unmounted, on the same presence-gates-mounting
// rule the rest of the service follows.
type OpsReportStore interface {
	// OpsReport aggregates the book. since bounds the daily deposit series.
	OpsReport(ctx context.Context, since time.Time) (OpsReport, error)
	// ListWalletsForOps lists live (non-tombstoned) wallets, newest activity
	// first.
	ListWalletsForOps(ctx context.Context, q WalletListQuery) ([]OpsWalletRow, error)
	// ReadWalletForOps returns one wallet, or (nil, nil) when the subject has
	// none.
	ReadWalletForOps(ctx context.Context, subjectID string) (*OpsWalletRow, error)
	// ListFeeSchedules returns every schedule, current first.
	ListFeeSchedules(ctx context.Context) ([]FeeScheduleRow, error)
}
