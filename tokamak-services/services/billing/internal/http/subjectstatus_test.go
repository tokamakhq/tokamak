package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	billingdatabase "tokamak/billing/internal/infrastructure/database"
	"tokamak/billing/internal/infrastructure/ledger"
	"tokamak/contract/billingcontract"
)

// ── GET /internal/v1/subjects/{id}/status, over the real store ──────────────
//
// The transport tests below run against Postgres rather than the fake store, and
// the reason is what is actually being tested: this route's contract is a WIRE
// SHAPE that another service's client is already written against, and the fake
// store can only prove that this package copies its own structs faithfully. What
// has to hold is that a real wallet, read through the real query and rendered
// through the real DTO, produces a body core's decoder accepts and admits on.
//
// Every test skips without a DSN, on the same contract the rest of the suite
// uses, so `go test ./...` still needs no infrastructure.

const statusTestDBEnv = "TOKAMAK_BILLING_TEST_DB_DSN"

// canonicalAmount is what core requires of every money field on this wire: a
// decimal STRING rendered at the 12-digit canonical scale.
//
// It is a regex rather than a round trip through this service's own money type on
// purpose. The property being tested is that the BYTES core receives are
// parseable and canonical; re-rendering them with the producer's formatter would
// prove only that the producer agrees with itself.
var canonicalAmount = regexp.MustCompile(`^-?[0-9]+\.[0-9]{12}$`)

// peerActivationModes is a LITERAL COPY of the mode set core's decoder accepts
// (billingattempt.Mode, plan §4.8), not a call into this service's own
// ActivationState.Valid().
//
// Checking the wire against the producer's own predicate proves only that the
// producer agrees with itself: if this service learned a sixth mode and started
// emitting it, that check would keep passing while core failed the read closed
// on a value its build does not know. A literal copy fails instead, which is the
// point at which somebody has to go and add the mode on the other side too.
var peerActivationModes = map[string]bool{
	"DISABLED": true, "SHADOW": true, "ENFORCING": true,
	"ENFORCED": true, "PAUSED_CLOSED": true,
}

// peerClockSkew and peerLeaseCeiling are core's defaults, restated here for the
// same reason — the assertions below are about what the PEER accepts.
const (
	peerClockSkew    = time.Minute
	peerLeaseCeiling = 30 * time.Second
)

// statusHarness is one throwaway schema, a store over it and the real router.
type statusHarness struct {
	store  *ledger.Store
	router *gin.Engine
	now    time.Time
	policy billing.StatusPolicy
}

func newStatusHarness(t *testing.T) *statusHarness {
	t.Helper()
	dsn := os.Getenv(statusTestDBEnv)
	if dsn == "" {
		t.Skip(statusTestDBEnv + " not set; skipping DB-backed status test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "billing_st_" + hex.EncodeToString(raw)
	ctx := context.Background()
	if err := billingdatabase.RunMigrations(ctx, billingdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}

	h := &statusHarness{
		// Pinned, and ANCHORED to the wall clock rather than to a fixed date: the
		// assertions below compare the issued expiries against `now`, and a fixed
		// anchor would make every one of them measure the offset from today
		// instead of the behaviour.
		now:    time.Now().UTC().Truncate(time.Second),
		policy: billing.DefaultStatusPolicy(),
	}
	store, err := ledger.Open(ctx, ledger.Config{
		DSN:       dsn,
		Schema:    schema,
		Retention: billing.DefaultRetentionPolicy(),
		MaxConns:  8,
		Now:       func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h.store = store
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

	gin.SetMode(gin.TestMode)
	// The PRODUCTION constructor, so the route's mounting, its middleware and its
	// fail-closed gating are exercised rather than reassembled by the test. The
	// handler therefore samples the wall clock while the store samples the pinned
	// one; the two differ by the test's own runtime, which is why every expiry
	// assertion below is an INEQUALITY against a bound rather than an equality
	// against an instant.
	router, err := NewRouter(ctx, Config{
		InternalServiceTokens: testServiceToken,
		Retention:             billing.DefaultRetentionPolicy(),
		Status:                h.policy,
	}, store)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	h.router = router
	return h
}

func (h *statusHarness) subject(t *testing.T, n int) string {
	t.Helper()
	id := fmt.Sprintf("org_%016x", n)
	if _, _, err := h.store.ProvisionWallet(context.Background(), id); err != nil {
		t.Fatalf("provision %s: %v", id, err)
	}
	return id
}

func (h *statusHarness) deposit(t *testing.T, subject, depositID, principal string) {
	t.Helper()
	if _, err := h.store.CreditDeposit(context.Background(), ledger.CreditDepositCommand{
		SubjectID: subject,
		DepositID: depositID,
		Principal: money.MustParse(principal),
		Now:       h.now,
	}); err != nil {
		t.Fatalf("credit deposit: %v", err)
	}
}

// statusBody is the wire shape core decodes, transcribed from the contract
// rather than from this package's DTO on purpose: a test that reuses the
// producer's struct proves only that the producer agrees with itself.
type statusBody struct {
	BillingSubjectID string `json:"billing_subject_id"`
	Activation       struct {
		Mode       string     `json:"mode"`
		Epoch      int64      `json:"epoch"`
		ValidUntil *time.Time `json:"valid_until"`
	} `json:"activation"`
	Status *struct {
		LeaseID string `json:"lease_id"`
		// AZ-32 puts the subject ON THE LEASE. Transcribed here because the lease
		// is a value core retains and re-checks later (AZ-33), so it outlives this
		// envelope — and once detached, a lease with no subject is bound only by
		// whatever key its holder filed it under.
		BillingSubjectID string     `json:"billing_subject_id"`
		Status           string     `json:"status"`
		FreezeEpoch      int64      `json:"freeze_epoch"`
		IssuedAt         *time.Time `json:"issued_at"`
		NotAfter         *time.Time `json:"not_after"`
	} `json:"status"`
	Credits struct {
		LedgerBalance   string `json:"ledger_balance"`
		Available       string `json:"available"`
		Reserved        string `json:"reserved"`
		OutstandingDebt string `json:"outstanding_debt"`
	} `json:"credits"`
}

func (h *statusHarness) get(t *testing.T, subject, bearer string) (int, statusBody, string) {
	t.Helper()
	e := env{router: h.router}
	rr := e.call(t, http.MethodGet, "/internal/v1/subjects/"+subject+"/status", bearer, "")
	var body statusBody
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode status body: %v (%s)", err, rr.Body.String())
		}
	}
	return rr.Code, body, rr.Body.String()
}

// TestSubjectStatusAnswersTheContractShape is the contract test.
//
// It applies, verbatim, the checks core's StatusClient and activation cache make
// on the answer. Each one is a REFUSAL on that side, so a body that fails any of
// them is a deployment where the paid path 503s or the free path never admits —
// and neither is visible from this side unless the peer's rules are asserted
// here.
func TestSubjectStatusAnswersTheContractShape(t *testing.T) {
	h := newStatusHarness(t)
	subject := h.subject(t, 0x5801)
	h.deposit(t, subject, "dep-shape", "12.5")

	code, body, raw := h.get(t, subject, testServiceToken)
	if code != http.StatusOK {
		t.Fatalf("status = %d (%s)", code, raw)
	}

	// The answer must be ABOUT the subject that was asked about. Core refuses one
	// that is not, because a misrouted answer is otherwise an authorization: org
	// A's request answered with org B's OK status and epoch.
	if body.BillingSubjectID != subject {
		t.Fatalf("billing_subject_id = %q, want %q", body.BillingSubjectID, subject)
	}

	// The activation half. An unrecognised mode is failed closed by core, and a
	// missing or already-past valid_until is refused rather than defaulted.
	if !peerActivationModes[body.Activation.Mode] {
		t.Fatalf("activation.mode = %q, which core's decoder does not accept; it fails such a "+
			"read closed rather than defaulting to DISABLED", body.Activation.Mode)
	}
	if body.Activation.ValidUntil == nil {
		t.Fatal("activation.valid_until is absent; core refuses the read rather than inventing one")
	}
	if !body.Activation.ValidUntil.After(h.now) {
		t.Fatalf("activation.valid_until %s has already passed", body.Activation.ValidUntil)
	}
	if got := body.Activation.ValidUntil.Sub(h.now); got <= peerClockSkew {
		t.Fatalf("activation.valid_until is only %s ahead; core's clock-skew allowance is %s and "+
			"it REFUSES an entry that arrives inside it", got, peerClockSkew)
	}

	// The lease half (ADR-0001 §10).
	if body.Status == nil {
		t.Fatal("no status lease for an ACTIVE, unfrozen, solvent subject: every free-model " +
			"request would be refused 503 (AT-5)")
	}
	if body.Status.LeaseID == "" {
		t.Fatal("the lease carries no lease_id; core keys the lease's PRESENCE on it, so an " +
			"empty one is an absent lease with extra bytes")
	}
	// AZ-32's lease shape names the subject ON THE LEASE. The envelope's own copy
	// does not stand in for it: core retains the lease and re-checks it later
	// (AZ-33), by which point the envelope is gone, and a lease that certifies OK
	// for the wrong subject is free inference billed to nobody.
	if body.Status.BillingSubjectID != subject {
		t.Fatalf("status.billing_subject_id = %q, want %q; AZ-32 fixes the lease shape as "+
			"{lease_id, billing_subject_id, status, freeze_epoch, issued_at, not_after} and the "+
			"lease outlives the response it arrived in",
			body.Status.BillingSubjectID, subject)
	}
	if body.Status.Status != string(billingcontract.SubjectStatusOK) {
		t.Fatalf("status.status = %q, want OK", body.Status.Status)
	}
	if body.Status.IssuedAt == nil || body.Status.NotAfter == nil {
		t.Fatal("a lease with no issued_at/not_after has no expiry to be bounded by")
	}
	// AZ-35 as core evaluates it: an ABSOLUTE comparison against the entry.
	if body.Status.NotAfter.After(*body.Activation.ValidUntil) {
		t.Fatalf("the lease (not_after %s) outlives its activation entry (valid_until %s)",
			body.Status.NotAfter, body.Activation.ValidUntil)
	}
	// …and the consumer's ceiling on the lease's own lifetime.
	span := body.Status.NotAfter.Sub(*body.Status.IssuedAt)
	if span > peerLeaseCeiling {
		t.Fatalf("the lease spans %s; core's AZ-35 ceiling is %s", span, peerLeaseCeiling)
	}
	// THE FREE PATH HAS NO HOLE. Core serves the lease out of the same cache entry
	// it caches activation in and refreshes that entry at `valid_until − skew`, so
	// a lease that expires before then leaves every free request in between
	// refused 503 with a healthy billing service. This is the assertion that
	// catches a sub-second truncation mismatch as well as a misconfigured pair.
	refreshAt := body.Activation.ValidUntil.Add(-peerClockSkew)
	if body.Status.NotAfter.Before(refreshAt) {
		t.Fatalf("the lease expires at %s but core keeps the entry until %s; free-model requests "+
			"would be refused for the %s in between",
			body.Status.NotAfter, refreshAt, refreshAt.Sub(*body.Status.NotAfter))
	}
	// The lease is issued at or before the instant the snapshot was read, never
	// after it: it certifies a state, and a certificate stamped later than the
	// state it describes is one a stale replica cannot recognise as stale.
	if body.Status.IssuedAt.After(h.now.Add(time.Second)) {
		t.Fatalf("the lease claims issued_at %s, which is later than the read began (%s)",
			body.Status.IssuedAt, h.now)
	}

	// Every amount is a DECIMAL STRING at the canonical scale, never a JSON
	// number: core parses them with a decimal decoder and a float money value is
	// a rounding error waiting for a large enough figure.
	for name, amount := range map[string]string{
		"ledger_balance":   body.Credits.LedgerBalance,
		"available":        body.Credits.Available,
		"reserved":         body.Credits.Reserved,
		"outstanding_debt": body.Credits.OutstandingDebt,
	} {
		if !canonicalAmount.MatchString(amount) {
			t.Fatalf("credits.%s = %q, want a decimal STRING at the canonical 12-digit scale",
				name, amount)
		}
	}
	if body.Credits.Available != "12.500000000000" {
		t.Fatalf("credits.available = %q", body.Credits.Available)
	}
}

// TestSubjectStatusIsNeverCached pins the response header.
//
// The body carries an authority-issued expiry and a lease bound to an instant, so
// a copy served from an intermediary after either has passed is exactly the stale
// entry two-phase activation exists to make impossible.
func TestSubjectStatusIsNeverCached(t *testing.T) {
	h := newStatusHarness(t)
	subject := h.subject(t, 0x5802)
	e := env{router: h.router}
	rr := e.call(t, http.MethodGet, "/internal/v1/subjects/"+subject+"/status", testServiceToken, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rr.Header().Get("Cache-Control"))
	}
}

// TestSubjectStatusIsBehindTheServiceToken pins that the route is on the
// cluster-private surface and behind the same credential as the money API. The
// answer names an org's balance, its freeze state and its enrolment.
func TestSubjectStatusIsBehindTheServiceToken(t *testing.T) {
	h := newStatusHarness(t)
	subject := h.subject(t, 0x5803)
	for _, bearer := range []string{"", "wrong-but-long-enough-token-0000000000"} {
		code, _, _ := h.get(t, subject, bearer)
		if code != http.StatusUnauthorized {
			t.Fatalf("bearer %q = %d, want 401", bearer, code)
		}
	}
}

// TestSubjectStatusRefusesAnUnprovisionedSubjectWith503 pins the row of the
// contract table that is easiest to get wrong.
//
// 404 is the tempting answer — "no wallet, so not enrolled, so proceed unbilled"
// — and it is exactly the reasoning that un-bills an enforced org during a
// routing mistake. Enrolment is the ACTIVATION STATE, and billing has none to
// report. Authorize already answers 503 here, and a status read that were more
// permissive than the authorization it precedes would be the hole.
func TestSubjectStatusRefusesAnUnprovisionedSubjectWith503(t *testing.T) {
	h := newStatusHarness(t)
	e := env{router: h.router}
	rr := e.call(t, http.MethodGet,
		"/internal/v1/subjects/org_00000000deadbeef/status", testServiceToken, "")
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Error("a 503 must carry Retry-After (AZ-30)")
	}
	var out errorEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Error.Code != billing.CodeBillingUnavailable {
		t.Fatalf("code = %q, want %q", out.Error.Code, billing.CodeBillingUnavailable)
	}
}

// TestSubjectStatusRefusesAMalformedSubject pins BS-2 at the boundary. Core
// path-escapes the value because it comes out of a database column, and billing
// validates the shape for the same reason: a subject id billing does not
// recognise is a payer it cannot attribute money to.
func TestSubjectStatusRefusesAMalformedSubject(t *testing.T) {
	h := newStatusHarness(t)
	e := env{router: h.router}
	rr := e.call(t, http.MethodGet,
		"/internal/v1/subjects/not-an-org/status", testServiceToken, "")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", rr.Code, rr.Body.String())
	}
}

// TestSubjectStatusReportsFreezeAndDebtWithTheirEpoch walks the two states that
// make a free refusal SPECIFIC instead of opaque, and pins that the epoch moves
// with them.
func TestSubjectStatusReportsFreezeAndDebtWithTheirEpoch(t *testing.T) {
	h := newStatusHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x5804)
	h.deposit(t, subject, "dep-freeze", "10")

	_, ok, _ := h.get(t, subject, testServiceToken)
	baseEpoch := ok.Status.FreezeEpoch

	if _, err := h.store.SetFreeze(ctx, billing.FreezeCommand{
		SubjectID: subject, Freeze: true, Reason: "status test", Actor: "test", Now: h.now,
	}); err != nil {
		t.Fatal(err)
	}
	_, frozen, raw := h.get(t, subject, testServiceToken)
	if frozen.Status == nil || frozen.Status.Status != string(billingcontract.SubjectStatusFrozen) {
		t.Fatalf("a frozen wallet must lease a FROZEN status so core answers the freeze response "+
			"rather than a retryable 503: %s", raw)
	}
	if frozen.Status.FreezeEpoch <= baseEpoch {
		t.Fatalf("freeze_epoch %d did not advance past %d; AZ-34's bump is what invalidates "+
			"every outstanding lease without reaching its holder",
			frozen.Status.FreezeEpoch, baseEpoch)
	}

	if _, err := h.store.SetFreeze(ctx, billing.FreezeCommand{
		SubjectID: subject, Freeze: false, Reason: "status test", Actor: "test", Now: h.now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.ApplyReversal(ctx, billing.ReversalCommand{
		SubjectID:  subject,
		DisputeID:  "ext-refund-status",
		DepositID:  "dep-freeze",
		Amount:     money.MustParse("25"),
		IncurredAt: h.now,
		Origin:     billing.ReversalOriginExternalRefund,
		Now:        h.now,
	}); err != nil {
		t.Fatal(err)
	}
	_, indebt, raw := h.get(t, subject, testServiceToken)
	if indebt.Status == nil || indebt.Status.Status != string(billingcontract.SubjectStatusInDebt) {
		t.Fatalf("a wallet in debt must lease IN_DEBT so the free refusal is the 402 the plan "+
			"§4.7 debt row requires: %s", raw)
	}
	if indebt.Status.FreezeEpoch <= frozen.Status.FreezeEpoch {
		t.Fatalf("freeze_epoch %d did not advance past %d across the debt crossing",
			indebt.Status.FreezeEpoch, frozen.Status.FreezeEpoch)
	}
	if indebt.Credits.OutstandingDebt == "0.000000000000" {
		t.Fatal("the balance projection reports no debt for a wallet that owes money")
	}
}

// TestAuthorizationResponseCarriesItsCurrency is the second blocker, on the wire.
//
// Core reads `currency` off the top level of the authorization response and FAILS
// CLOSED without it: an amount with no currency is not a money value, and a hold
// denominated in something else does not bound the request at all. The REPLAY
// half is asserted too, because AZ-12 makes a retry answer with the stored result
// and core validates that answer exactly like the first one.
func TestAuthorizationResponseCarriesItsCurrency(t *testing.T) {
	h := newStatusHarness(t)
	subject := h.subject(t, 0x5805)
	h.deposit(t, subject, "dep-wire-currency", "50")

	body := fmt.Sprintf(`{"charge_event_id":"ce-wire-1","billing_subject_id":%q,
		"max_amount":"3.000000000000","currency":"USD","pricing_version":"pv-1",
		"operation_epoch":%q}`, subject, h.now.Format(time.RFC3339Nano))

	e := env{router: h.router}
	for _, pass := range []string{"issue", "replay"} {
		rr := e.call(t, http.MethodPost, "/internal/v1/authorizations", testServiceToken, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status = %d (%s)", pass, rr.Code, rr.Body.String())
		}
		var out struct {
			Currency string `json:"currency"`
			Reserved string `json:"reserved"`
			State    string `json:"state"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v", pass, err)
		}
		if out.Currency != "USD" {
			t.Fatalf("%s: currency = %q; core refuses a ceiling it cannot denominate", pass, out.Currency)
		}
		// Core requires the granted ceiling to be canonically rendered AND exactly
		// equal to what it asked for: a non-canonical rendering makes the peer's own
		// retry compare DIVERGENT (§6 compares operations as strings), and a
		// non-positive one bounds nothing (AZ-27).
		if out.Reserved != "3.000000000000" {
			t.Fatalf("%s: reserved = %q, want the full ceiling at the canonical scale", pass, out.Reserved)
		}
		if out.State != string(billingcontract.AuthorizationActive) {
			t.Fatalf("%s: state = %q", pass, out.State)
		}
	}
}
