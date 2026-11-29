package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	billingdatabase "tokamak/billing/internal/infrastructure/database"
	"tokamak/contract/billingcontract"
	"tokamak/contract/dbutil"
)

// testDBEnv is the DSN a DB-backed test needs. Unset skips, so `go test ./...`
// needs no infrastructure — the same contract auth's migration tests use.
const testDBEnv = "TOKAMAK_BILLING_TEST_DB_DSN"

// fixedNow pins the clock. Money code that reads time.Now() directly cannot be
// tested for a replay horizon at all, so the store takes an injected clock and
// every test uses this instant.
var fixedNow = time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)

// harness is one throwaway schema plus a store pointed at it.
type harness struct {
	store  *Store
	schema string
	dsn    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv(testDBEnv)
	if dsn == "" {
		t.Skip(testDBEnv + " not set; skipping DB-backed ledger test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "billing_t_" + hex.EncodeToString(raw)

	ctx := context.Background()
	if err := billingdatabase.RunMigrations(ctx, billingdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}
	store, err := Open(ctx, Config{
		DSN:       dsn,
		Schema:    schema,
		Retention: billing.DefaultRetentionPolicy(),
		MaxConns:  12,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h := &harness{store: store, schema: schema, dsn: dsn}
	t.Cleanup(func() {
		store.Close()
		pool, perr := pgxpool.New(context.Background(), dsn)
		if perr != nil {
			t.Logf("cleanup pool: %v", perr)
			return
		}
		defer pool.Close()
		if _, derr := pool.Exec(context.Background(),
			fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)); derr != nil {
			t.Logf("cleanup: drop schema %s: %v", schema, derr)
		}
	})
	return h
}

// subject provisions a wallet and returns its billing subject id. Each harness
// gets a distinct id per call so one test can hold several wallets.
func (h *harness) subject(t *testing.T, n int) string {
	t.Helper()
	id := fmt.Sprintf("org_%016x", n)
	if _, _, err := h.store.ProvisionWallet(context.Background(), id); err != nil {
		t.Fatalf("provision %s: %v", id, err)
	}
	return id
}

// deposit credits a principal, which is how every test gets spendable money.
func (h *harness) deposit(t *testing.T, subject, depositID, principal string, refundableUntil *time.Time) CreditDepositResult {
	t.Helper()
	res, err := h.store.CreditDeposit(context.Background(), CreditDepositCommand{
		SubjectID:       subject,
		DepositID:       depositID,
		Principal:       money.MustParse(principal),
		RefundableUntil: refundableUntil,
		Now:             fixedNow,
	})
	if err != nil {
		t.Fatalf("credit deposit %s: %v", depositID, err)
	}
	return res
}

func (h *harness) wallet(t *testing.T, subject string) billing.Wallet {
	t.Helper()
	w, err := h.store.ReadWallet(context.Background(), subject)
	if err != nil {
		t.Fatalf("read wallet %s: %v", subject, err)
	}
	return w
}

// assertInvariants runs the re-derived-from-rows check. It is called after every
// interesting transition in these tests, because LG-1 holding at the END of a
// sequence is much weaker than it holding after each step.
func (h *harness) assertInvariants(t *testing.T, subject string) {
	t.Helper()
	failures, err := h.store.CheckWalletInvariants(context.Background(), subject)
	if err != nil {
		t.Fatalf("check invariants: %v", err)
	}
	if len(failures) > 0 {
		t.Fatalf("wallet %s violates its invariants: %v", subject, failures)
	}
}

// assertBalances asserts the four figures the credits surface exposes, so a
// worked example can be transcribed straight from the ADR's table.
func (h *harness) assertBalances(t *testing.T, subject, ledger, grants, debt, reservedAuth string) {
	t.Helper()
	w := h.wallet(t, subject)
	check := func(name string, got money.Amount, want string) {
		if got != money.MustParse(want) {
			t.Errorf("%s: %s = %s, want %s", subject, name, got, want)
		}
	}
	check("ledger_balance", w.LedgerBalance, ledger)
	check("grant_remaining_total", w.GrantRemainingTotal, grants)
	check("outstanding_debt", w.OutstandingDebt, debt)
	check("reserved_authorizations", w.ReservedAuthorizations, reservedAuth)
	h.assertInvariants(t, subject)
}

func (h *harness) grantByKind(t *testing.T, subject string, kind billing.GrantKind) []billing.Grant {
	t.Helper()
	lots, err := h.store.ListGrants(context.Background(), subject)
	if err != nil {
		t.Fatal(err)
	}
	var out []billing.Grant
	for _, l := range lots {
		if l.Kind == kind {
			out = append(out, l)
		}
	}
	return out
}

// authorize issues a hold.
func (h *harness) authorize(t *testing.T, subject, chargeEventID, maxAmount string) billing.OperationResult {
	t.Helper()
	res, err := h.store.Authorize(context.Background(), billing.AuthorizeCommand{
		ChargeEventID:  chargeEventID,
		SubjectID:      subject,
		MaxAmount:      money.MustParse(maxAmount),
		Currency:       "USD",
		PricingVersion: "pv-1",
		OperationEpoch: fixedNow,
		OpID:           "op-" + chargeEventID,
		Now:            fixedNow,
	})
	if err != nil {
		t.Fatalf("authorize %s: %v", chargeEventID, err)
	}
	return res
}

// capture builds a well-formed CAPTURE envelope for `charge` against `ceiling`,
// with the rated cost equal to the charge — i.e. the ordinary under-ceiling
// settlement, where AT-28d requires customer_charge == min(rated, ceiling).
func captureEnvelope(executionID, charge, ceiling string, fence int64) billing.Resolution {
	return billing.Resolution{
		Kind:                    billingcontract.ResolutionCapture,
		ExecutionID:             executionID,
		Currency:                "USD",
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "sp-1",
		RatedActualKnown:        true,
		RatedActual:             money.MustParse(charge),
		CustomerCharge:          money.MustParse(charge),
		AuthorizedAmount:        money.MustParse(ceiling),
		LossKind:                billingcontract.LossNone,
		FenceToken:              fence,
		// AT-19c: the envelope carries its own timestamp, and AT-19a makes it
		// immutable, so billing cannot substitute a receipt-time one.
		OccurredAt: fixedNow,
	}
}

// releaseEnvelope builds the audited evidence-free RELEASE of AZ-25:
// loss_kind EXPOSURE_ONLY with exposure_bound equal to the ceiling, and the
// bound explicitly NOT recorded as realized loss.
func releaseEnvelope(executionID, ceiling string, fence int64) billing.Resolution {
	return billing.Resolution{
		Kind:                    billingcontract.ResolutionRelease,
		ExecutionID:             executionID,
		Currency:                "USD",
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "sp-1",
		ReleaseReason:           "evidence_window_expired",
		EvidenceKind:            billingcontract.EvidenceAbsent,
		RatedActualKnown:        false,
		AuthorizedAmount:        money.MustParse(ceiling),
		LossKind:                billingcontract.LossExposureOnly,
		ExposureBound:           money.MustParse(ceiling),
		FenceToken:              fence,
		OccurredAt:              fixedNow,
	}
}

func (h *harness) resolve(t *testing.T, chargeEventID string, res billing.Resolution) billing.OperationResult {
	t.Helper()
	out, err := h.store.Resolve(context.Background(), billing.ResolveCommand{
		ChargeEventID:  chargeEventID,
		Resolution:     res,
		OperationEpoch: fixedNow,
		OpID:           "op-resolve-" + chargeEventID,
		Now:            fixedNow,
	})
	if err != nil {
		t.Fatalf("resolve %s: %v", chargeEventID, err)
	}
	return out
}

func (h *harness) cancel(t *testing.T, chargeEventID string) billing.OperationResult {
	t.Helper()
	out, err := h.store.Cancel(context.Background(), billing.CancelCommand{
		ChargeEventID:   chargeEventID,
		CancelReason:    "coordinator_abort",
		NonContactProof: "attempt never reached DISPATCHING",
		OperationEpoch:  fixedNow,
		OpID:            "op-cancel-" + chargeEventID,
		Now:             fixedNow,
	})
	if err != nil {
		t.Fatalf("cancel %s: %v", chargeEventID, err)
	}
	return out
}

func (h *harness) strand(t *testing.T, chargeEventID string) billing.OperationResult {
	t.Helper()
	out, err := h.store.Strand(context.Background(), billing.StrandCommand{
		ChargeEventID:  chargeEventID,
		StrandReason:   "provider outcome unknown",
		OperationEpoch: fixedNow,
		OpID:           "op-strand-" + chargeEventID,
		Now:            fixedNow,
	})
	if err != nil {
		t.Fatalf("strand %s: %v", chargeEventID, err)
	}
	return out
}

// rawPool opens a second pool for the assertions that have to read rows the
// store deliberately does not expose (effect counts, allocation rows).
func (h *harness) rawPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	bound, berr := dbutil.WithSearchPath(h.dsn, h.schema)
	if berr != nil {
		t.Fatal(berr)
	}
	pool, err := pgxpool.New(context.Background(), bound)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func (h *harness) countEffects(t *testing.T, effectType, sourceID string) int {
	t.Helper()
	var n int
	if err := h.rawPool(t).QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_effects WHERE effect_type = $1 AND source_id = $2`,
		effectType, sourceID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func requireCode(t *testing.T, res billing.OperationResult, wantStatus int, wantCode string) {
	t.Helper()
	if res.HTTPStatus != wantStatus || res.Code != wantCode {
		t.Fatalf("got %d %s (decided by %s, problem %q), want %d %s",
			res.HTTPStatus, res.Code, res.DecidedBy, res.Problem, wantStatus, wantCode)
	}
}
