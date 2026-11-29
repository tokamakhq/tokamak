// Package creditgate_test drives the plan §4.7 truth table end to end, through a
// real gin engine, the real admission coordinator, the real HTTP clients, and a
// fake billing service that speaks the billing service's own wire shapes.
//
// WHAT "END TO END" MEANS HERE, precisely, because the phrase is often used to
// mean less than it says. Everything C1 owns is REAL in these tests: the gin
// request pipeline, contract.AuthorizedRequest, the credit gate, the ceiling
// calculator, the coordinator's saga, the activation cache with its valid_until
// and epoch rules, the status-lease validation, the authorization HTTP client
// (over a real net/http round trip to httptest), the writers, and the ADR-0001 §9
// refusal table. Two things are fakes and are named as such: the attempt
// repository (in-memory, so a Postgres instance is not required to assert an HTTP
// status — the repository's own concurrency properties are covered by the
// DB-backed suite in infra/database/migrationtest) and the upstream model
// provider, which C1 never reaches on any refusal path.
//
// The five producers are driven through their OWN classifications, dialects and
// unit shapes, so a producer wired with the wrong classification or the wrong
// dialect default fails here rather than in production.
package creditgate_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

const (
	testSubject = "org_00000000000000ab"
	testOrgID   = int64(42)
)

// ── The fake billing service ────────────────────────────────────────────────
//
// It answers on the BILLING SERVICE's own wire shapes rather than on the shapes
// ADR-0001's prose implies, because those differ and the difference is what would
// silently destroy every differentiated refusal: the B2 branch nests code/message
// under "error" on refusals and reports the granted ceiling as `reserved` rather
// than `authorized_amount`. Testing against the prose would have passed while
// production answered 503 to every out-of-credit customer.

type billingPeer struct {
	mu sync.Mutex

	// activation is what the status endpoint reports.
	mode        billingattempt.Mode
	epoch       int64
	validFor    time.Duration
	statusCode  billingcontract.SubjectStatus
	freezeEpoch int64
	leaseFor    time.Duration
	omitLease   bool
	omitValid   bool

	// authorize scripts the Authorize answer.
	refuseStatus int
	refuseCode   string
	omitCurrency bool
	reserveOnly  bool

	statusFails    bool
	authorizeFails bool

	// answerAboutSubject makes the status response name a DIFFERENT subject than
	// the one asked about, modelling a misroute. Core must refuse it rather than
	// authorize one org's free traffic on another's status.
	answerAboutSubject string

	authorizes int
	cancels    int
	statuses   int
}

func newPeer() *billingPeer {
	return &billingPeer{
		mode:        billingattempt.ModeEnforced,
		epoch:       7,
		validFor:    30 * time.Second,
		statusCode:  billingcontract.SubjectStatusOK,
		freezeEpoch: 3,
		leaseFor:    30 * time.Second,
	}
}

func (p *billingPeer) serve(t testing.TB) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/internal/v1/subjects/", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.statuses++
		require.Equal(t, "Bearer svc-token", r.Header.Get("Authorization"),
			"core->billing is a service-token call; the subject travels in the path, never as an identity")
		if p.statusFails {
			writeNested(w, http.StatusServiceUnavailable, "billing_unavailable", "peer is down")
			return
		}
		now := time.Now()
		answered := testSubject
		if p.answerAboutSubject != "" {
			answered = p.answerAboutSubject
		}
		body := map[string]any{
			"billing_subject_id": answered,
			"activation": map[string]any{
				"mode":  string(p.mode),
				"epoch": p.epoch,
			},
			"credits": map[string]any{
				"ledger_balance": "12.500000000000", "available": "10.000000000000",
				"reserved": "2.500000000000", "outstanding_debt": "0.000000000000",
			},
		}
		if !p.omitValid {
			body["activation"].(map[string]any)["valid_until"] = now.Add(p.validFor).Format(time.RFC3339Nano)
		}
		if !p.omitLease {
			body["status"] = map[string]any{
				"lease_id":     "lease_1",
				"status":       string(p.statusCode),
				"freeze_epoch": p.freezeEpoch,
				"issued_at":    now.Format(time.RFC3339Nano),
				"not_after":    now.Add(p.leaseFor).Format(time.RFC3339Nano),
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})

	mux.HandleFunc("/internal/v1/authorizations", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.authorizes++
		if p.authorizeFails {
			// A transport-shaped failure: the caller cannot tell whether the hold
			// was created, which is crash point K2.
			hj, _ := w.(http.Hijacker)
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		var req struct {
			MaxAmount string `json:"max_amount"`
			Currency  string `json:"currency"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)

		if p.refuseStatus != 0 {
			writeNested(w, p.refuseStatus, p.refuseCode, "scripted refusal")
			return
		}
		// The grant, in the billing service's own shape.
		body := map[string]any{
			"charge_event_id": "ignored",
			"state":           "ACTIVE",
			"code":            billingcontract.CodeAuthorized,
			"reserved":        req.MaxAmount,
		}
		if !p.reserveOnly {
			body["authorized_amount"] = req.MaxAmount
		}
		if !p.omitCurrency {
			body["currency"] = req.Currency
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})

	mux.HandleFunc("/internal/v1/authorizations/", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			p.cancels++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":"CANCELLED","code":"` + billingcontract.CodeCancelled + `"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// writeNested renders a refusal the way the billing service actually does: the
// code, message and retry hint under "error", not at the top level.
func writeNested(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	w.WriteHeader(status)
	body := map[string]any{"error": map[string]any{"code": code, "message": message}}
	if status == http.StatusServiceUnavailable {
		body["error"].(map[string]any)["retry_after_seconds"] = 5
	}
	_ = json.NewEncoder(w).Encode(body)
}

// ── The fakes that are genuinely fakes ──────────────────────────────────────

// memAttempts is an in-memory billingattempt.Repository + ProviderRepository +
// UnitOfWork. It exists so an HTTP-status assertion does not need a Postgres
// instance; the repository's real concurrency properties (FOR UPDATE, the
// transition triggers, the fence predicate, the one-in-flight-child index) are
// covered by the DB-backed suite under infra/database/migrationtest.
type memAttempts struct {
	mu   sync.Mutex
	rows map[uuid.UUID]*billingattempt.Attempt

	// children records the provider children in append order.
	//
	// AppendProvider used to discard them and return a constant sequence of 1,
	// which meant no test could see a second interaction at all — and a fallback IS
	// a second interaction, with its own request key and its own pricing version.
	// See fallback_test.go, which asserts on both.
	children []billingattempt.ProviderAttempt
}

func newMemAttempts() *memAttempts {
	return &memAttempts{rows: map[uuid.UUID]*billingattempt.Attempt{}}
}

func (m *memAttempts) Insert(_ context.Context, a *billingattempt.Attempt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *a
	m.rows[a.ExecutionID] = &cp
	return nil
}

func (m *memAttempts) Get(_ context.Context, id uuid.UUID) (*billingattempt.Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[id]
	if !ok {
		return nil, billingattempt.ErrNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memAttempts) Apply(_ context.Context, tr billingattempt.Transition) (billingattempt.TransitionOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[tr.ExecutionID]
	if !ok {
		return "", billingattempt.ErrNotFound
	}
	if row.State == tr.To {
		return billingattempt.OutcomeAlreadyAtTarget, nil
	}
	allowed := false
	for _, from := range tr.From {
		if row.State == from {
			allowed = true
		}
	}
	if !allowed {
		return "", billingattempt.ErrStateConflict
	}
	// THE FENCE PREDICATE, which C2's settlement depends on and C1 never exercised.
	// AT-19a guards the settle commit on `settlement_fence_token = :held`, and a fake
	// that ignored it would let a fenced-out handler commit — which is the one failure
	// the fence exists to make impossible.
	if tr.HeldFenceToken != nil && row.SettlementFenceToken != *tr.HeldFenceToken {
		return "", billingattempt.ErrFenceLost
	}
	row.State = tr.To
	if tr.SetFenceToken != nil {
		row.SettlementFenceToken = *tr.SetFenceToken
		row.SettlementOwner, row.SettlementLeaseUntil = nil, nil
	}
	if tr.AuthorizedAmount != nil {
		row.AuthorizedAmount = tr.AuthorizedAmount
	}
	if tr.LastError != "" {
		row.LastError = tr.LastError
	}
	if tr.CompensationNextAt != nil {
		row.CompensationNextAt = tr.CompensationNextAt
	}
	return billingattempt.OutcomeApplied, nil
}

func (m *memAttempts) ClaimOneForCompensation(_ context.Context, id uuid.UUID, c billingattempt.AttemptClaim) (*billingattempt.Attempt, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[id]
	if !ok {
		return nil, false, billingattempt.ErrNotFound
	}
	if row.State.IsTerminal() || row.State.ProviderContactPossible() {
		cp := *row
		return &cp, false, nil
	}
	row.CompensationClaimedAt = &c.Now
	owner := c.OwnerID
	row.CompensationOwner = &owner
	cp := *row
	return &cp, true, nil
}

func (m *memAttempts) RecordCompensationFailure(_ context.Context, id uuid.UUID, reason string, next time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[id]
	if !ok {
		return billingattempt.ErrNotFound
	}
	row.LastError = reason
	row.CompensationAttempts++
	row.CompensationNextAt = &next
	return nil
}

// ClaimFence is IMPLEMENTED rather than stubbed, because C2's settlement seam
// depends on it: a fenced-out handler has to be reachable in a test, and a stub
// that always answered false would make the fence race untestable from here.
//
// It reproduces the AT-23 predicate the real repository enforces — a strictly
// higher token, and no live lease held by somebody else.
func (m *memAttempts) ClaimFence(_ context.Context, c billingattempt.FenceClaim) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.rows[c.ExecutionID]
	if !ok || a == nil {
		return false, billingattempt.ErrNotFound
	}
	if a.SettlementLeaseUntil != nil && a.SettlementLeaseUntil.After(c.Now) {
		return false, nil
	}
	if c.NewToken <= a.SettlementFenceToken {
		return false, nil
	}
	a.SettlementFenceToken = c.NewToken
	owner, until := c.OwnerID, c.LeaseUntil
	a.SettlementOwner, a.SettlementLeaseUntil = &owner, &until
	return true, nil
}
func (m *memAttempts) ClaimForCompensation(context.Context, billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	return nil, nil
}
func (m *memAttempts) ClaimStrandRetries(context.Context, billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	return nil, nil
}
func (m *memAttempts) DischargeStrandObligation(context.Context, uuid.UUID) error { return nil }
func (m *memAttempts) ListStale(context.Context, time.Time, int) ([]billingattempt.Attempt, error) {
	return nil, nil
}
func (m *memAttempts) CountUncertain(context.Context) (int64, error) { return 0, nil }

// ListFinalizable is the C2 finalizer's query. The gate never calls it — these
// tests exercise admission — so the fake answers "nothing to finalize" rather
// than reimplementing the state filter a second time.
func (m *memAttempts) ListFinalizable(context.Context, time.Time, int) ([]billingattempt.Attempt, error) {
	return nil, nil
}

// CountUnfinished counts the rows this fake holds that have not reached a
// terminal state. It is DERIVED from the rows rather than stubbed to zero: the
// gate tests assert that a refusal leaves no unfinished attempt behind, and a
// constant would make that assertion pass without looking.
func (m *memAttempts) CountUnfinished(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, row := range m.rows {
		if !row.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

// AppendProvider assigns the child sequence the way the repository does — per
// attempt, by the repository rather than the caller — and keeps the row.
func (m *memAttempts) AppendProvider(_ context.Context, p *billingattempt.ProviderAttempt) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seq := 1
	for _, c := range m.children {
		if c.ExecutionID == p.ExecutionID {
			seq++
		}
	}
	cp := *p
	cp.ChildSeq = seq
	m.children = append(m.children, cp)
	return seq, nil
}

func (m *memAttempts) ListProviders(_ context.Context, id uuid.UUID) ([]billingattempt.ProviderAttempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []billingattempt.ProviderAttempt
	for _, c := range m.children {
		if c.ExecutionID == id {
			out = append(out, c)
		}
	}
	return out, nil
}

// providers returns every child appended through this fake, in append order.
func (m *memAttempts) providers() []billingattempt.ProviderAttempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]billingattempt.ProviderAttempt, len(m.children))
	copy(out, m.children)
	return out
}

// RecordProviderOutcome annotates the child, which is what makes a child
// RESOLVED. The no-op it replaces left every child permanently DISPATCHING, so
// OpenProviderCall's unresolvedChild check saw an interaction still in flight and
// refused any successor — a fallback could never have been tested at all.
//
// It keeps the repository's own precondition: a child is annotated only while it
// is still DISPATCHING, so a second writer's annotation matches nothing rather
// than overwriting the first's.
func (m *memAttempts) RecordProviderOutcome(_ context.Context, o billingattempt.ProviderOutcome) error {
	if err := o.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.children {
		c := &m.children[i]
		if c.ExecutionID != o.ExecutionID || c.ChildSeq != o.ChildSeq {
			continue
		}
		if c.State != billingattempt.ProviderDispatching {
			return nil
		}
		c.State = o.State
		c.Outcome = o.Outcome
		c.ProviderRequestID = o.ProviderRequestID
		finished := o.At
		c.FinishedAt = &finished
		return nil
	}
	return nil
}
func (m *memAttempts) AnnotateProvider(context.Context, *billingattempt.ProviderAttempt) error {
	return nil
}
func (m *memAttempts) ClaimStaleProviderCall(context.Context, billingattempt.ProviderCallClaim) (*billingattempt.ProviderAttempt, bool, error) {
	return nil, false, nil
}

func (m *memAttempts) Within(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}
func (m *memAttempts) InTransaction(context.Context) bool { return false }

// Outstanding is the row-derived exposure read, mirroring the Postgres query:
// CREDIT_AUTHORIZED attempts that are not in either terminal state, summed over
// authorized_amount.
//
// It is expressed as the COMPLEMENT of the terminal states, exactly as the SQL is,
// so a lifecycle state added later is counted as exposure by default —
// over-counting (refusing a little traffic) rather than under-counting (admitting
// past the bound).
func (m *memAttempts) Outstanding(_ context.Context, subject string) (billingadmission.Exposure, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := billingadmission.Exposure{Authorized: decimal.Zero}
	for _, row := range m.rows {
		if row.BillingSubjectID != subject {
			continue
		}
		if row.AdmissionKind != billingcontract.AdmissionCreditAuthorized {
			continue
		}
		if row.State == billingcontract.AttemptSettled || row.State == billingcontract.AttemptCancelled {
			continue
		}
		out.Count++
		if row.AuthorizedAmount != nil {
			out.Authorized = out.Authorized.Add(*row.AuthorizedAmount)
		}
	}
	return out, nil
}

func (m *memAttempts) all() []billingattempt.Attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]billingattempt.Attempt, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, *r)
	}
	return out
}

// memCatalog is the price catalog, in memory.
type memCatalog struct {
	entries map[string]pricing.Catalog
	// err models a catalog READ FAILURE, which must produce a retryable 503 rather
	// than the non-retryable 422 an unpriced model gets.
	err error
}

func (c memCatalog) LookupCatalog(model string) (pricing.Catalog, bool, error) {
	if c.err != nil {
		return pricing.Catalog{}, false, c.err
	}
	e, ok := c.entries[model]
	return e, ok, nil
}

func line(unit domainmodel.PriceUnit, micro int64) domainmodel.PriceLine {
	return domainmodel.PriceLine{Unit: unit, Amount: domainmodel.MicroUSD(micro), Currency: "USD"}
}

const (
	paidModel     = "vendor/paid-model"
	freeModel     = "vendor/free-model"
	unpricedModel = "vendor/unpriced-model"
	imageModel    = "vendor/image-model"
	// cachedModel carries all four token lines, so a settlement that reports the
	// cache classes has catalog lines to rate them on. paidModel deliberately
	// does not: its two-line shape is what the ceiling tests were written against.
	cachedModel = "vendor/cached-model"
)

func testCatalog() memCatalog {
	return memCatalog{entries: map[string]pricing.Catalog{
		paidModel: {
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 3000),
				line(domainmodel.Per1KCompletionTokens, 15000),
			},
			MaxCompletionTokens: 8192, ContextLength: 200000,
		},
		// PRICED AT ZERO, which is what makes it a free model rather than an
		// unpriced one. The distinction is the whole reason the ceiling has three
		// outcomes rather than two.
		freeModel: {
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 0),
				line(domainmodel.Per1KCompletionTokens, 0),
			},
			MaxCompletionTokens: 8192, ContextLength: 200000,
		},
		imageModel: {
			Lines: []domainmodel.PriceLine{line(domainmodel.PerImage, 40000)},
		},
		cachedModel: {
			Lines: []domainmodel.PriceLine{
				line(domainmodel.Per1KPromptTokens, 3000),
				line(domainmodel.Per1KCompletionTokens, 15000),
				line(domainmodel.Per1KCacheReadTokens, 300),
				line(domainmodel.Per1KCacheCreationTokens, 3750),
			},
			MaxCompletionTokens: 8192, ContextLength: 200000,
		},
		// unpricedModel is deliberately ABSENT: a lookup miss is what AZ-27
		// refuses 422, and an entry with no lines would be a different (and
		// weaker) test.
	}}
}

// ── The harness ─────────────────────────────────────────────────────────────

type rig struct {
	peer        *billingPeer
	srv         *httptest.Server
	gate        *creditgate.Gate
	attempts    *memAttempts
	cache       *billing.CachedActivationSource
	breaker     *billingbreaker.Breaker
	coordinator *billingadmission.Coordinator
	engine      *gin.Engine

	// subjectClaim is the `tokamak.billing.subject_id` the mounted producer stamps
	// on its principal. Empty is rigOpts.Unbound: an identity with an organization
	// and no payer claim.
	subjectClaim string
}

// rigOpts are the knobs a row test needs. The zero value is the ordinary
// enforcing deployment.
type rigOpts struct {
	// Unbound strips the signed `tokamak.billing.subject_id` claim from the
	// principal while LEAVING THE NUMERIC ORGANIZATION ID IN PLACE — the plan §4.7
	// / PB-3 unbound-principal row, in the exact shape auth emits it (an empty
	// subject, never an empty org id, once the active membership is gone).
	//
	// It used to make the org-id -> subject RESOLVER report unbound instead. That
	// could no longer reach the row after C1: the resolver is not on the payer path.
	Unbound bool

	// WithBreaker installs a REAL billingbreaker.Breaker over an in-memory store,
	// reached through the real infra adapter, so the trip API, the adapter, the
	// coordinator's port and the writer are all exercised rather than stubbed.
	WithBreaker bool

	// WithExposure installs the row-derived exposure reader, and Caps configures
	// the per-subject bounds. Both off by default: zero means "no cap", and a cap
	// firing in an unrelated test would make every other assertion depend on it.
	WithExposure bool
	Caps         billingadmission.Config

	// Limits counts reservations, for the tests that assert a bypassed request
	// still takes one.
	Limits *countingLimits

	// Catalog overrides the price catalog, for the tests that drive an incomplete
	// one or a read failure.
	Catalog pricing.CatalogSource

	// MaxChoices sets the per-request `n` cap. Zero (the default) leaves it
	// disabled, so the tests that assert on a priced multiplicity see the number
	// they asked for rather than a clamped one.
	MaxChoices int64
}

// countingLimits is a usage-limit reserver that records how often it was asked.
//
// It exists for one assertion that no other fake can make: that a request the
// coordinator BYPASSES still reserves. The gate holds the concrete
// *usagelimits.Service, so a test cannot substitute a port there — but the
// coordinator's LimitReserver IS a port, and a bypassed request must reach it
// through the gate's own reservation path rather than the coordinator's.
type countingLimits struct {
	mu       sync.Mutex
	reserves int
	cancels  int
	orgKey   []bool  // LimitReserveRequest.OrgKey, per reservation
	teams    []*uint // LimitReserveRequest.TeamID, per reservation
	// headroom is returned on every reservation when set.
	headroom *billingadmission.BudgetHeadroom
}

func (l *countingLimits) Reserve(_ context.Context, req billingadmission.LimitReserveRequest) (billingadmission.LimitReservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reserves++
	l.orgKey = append(l.orgKey, req.OrgKey)
	var team *uint
	if req.TeamID != nil {
		v := *req.TeamID
		team = &v
	}
	l.teams = append(l.teams, team)
	group := fmt.Sprintf("grp-%d", l.reserves)
	return billingadmission.LimitReservation{Allowed: true, GroupID: &group, Headroom: l.headroom}, nil
}

func (l *countingLimits) Cancel(context.Context, string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancels++
	return nil
}

// reserverFor picks the reservation port both the gate and the coordinator use.
// Sharing one instance is the point: the test then counts reservations wherever
// they were taken.
func reserverFor(opts rigOpts) billingadmission.LimitReserver {
	if opts.Limits != nil {
		return opts.Limits
	}
	return allowAllLimits{}
}

// rebuildGateWithCatalog rebuilds the rig's gate over a different price catalog,
// keeping everything else identical.
func rebuildGateWithCatalog(t testing.TB, r *rig, catalog pricing.CatalogSource) *creditgate.Gate {
	t.Helper()
	return creditgate.New(creditgate.Deps{
		Coordinator: r.coordinator,
		Subjects:    fixedSubject{},
		Catalog:     catalog,
		Reserver:    allowAllLimits{},
		Enabled:     r.cache.DeliveryEnabled,
		Authority:   func() bool { return r.cache.Ceiling() == billing.CeilingAuthority },
		Ceiling: billingceiling.Config{
			InputSafetyBasisPoints: billingceiling.NoInputSafetyMargin,
		},
		MaxImages:   10,
		WebSearches: 5,
	}, zerolog.New(io.Discard))
}

// buildRig wires the REAL components against the fake peer: the real status and
// authorization HTTP clients, the real activation cache, the real coordinator, the
// real gate, and (optionally) the real breaker and exposure reader.
func buildRig(t testing.TB, peer *billingPeer, ceiling billing.ModeCeiling) *rig {
	return buildRigWith(t, peer, ceiling, rigOpts{})
}

func buildRigWith(t testing.TB, peer *billingPeer, ceiling billing.ModeCeiling, opts rigOpts) *rig {
	t.Helper()
	srv := peer.serve(t)
	log := zerolog.New(io.Discard)
	cc := billing.ClientConfig{BaseURL: srv.URL, ServiceToken: "svc-token", Timeout: 5 * time.Second}

	status := billing.NewStatusClient(cc, log)
	cache, err := billing.NewCachedActivationSource(status, ceiling, 0, log)
	require.NoError(t, err)

	attempts := newMemAttempts()
	deps := billingadmission.Deps{
		Attempts:   attempts,
		Providers:  attempts,
		UOW:        attempts,
		Limits:     reserverFor(opts),
		Billing:    billing.NewAuthorizationClient(cc, log),
		Activation: cache,
		Status:     cache,
		Clock:      systemClock{},
		IDs:        uuidSource{},
	}

	var breaker *billingbreaker.Breaker
	if opts.WithBreaker {
		breaker = billingbreaker.New(newMemBreakerStore(), nil, time.Nanosecond, log)
		deps.Breaker = billing.NewBreakerGate(breaker)
	}
	if opts.WithExposure {
		deps.Exposure = attempts
	}

	cfg := opts.Caps
	cfg.MaxRequestDuration = 2 * time.Minute
	cfg.ClockSkewAllowance = 30 * time.Second
	cfg.EvidenceWindow = time.Hour
	cfg.StatusLeaseMaxLifetime = time.Minute

	var catalog pricing.CatalogSource = testCatalog()
	if opts.Catalog != nil {
		catalog = opts.Catalog
	}
	// The gate's reserver is the SAME port the coordinator uses, so a test can
	// count reservations on either path.
	var reserver billingadmission.LimitReserver = allowAllLimits{}
	if opts.Limits != nil {
		reserver = opts.Limits
	}

	coord := billingadmission.NewCoordinator(deps, cfg, log)
	gate := creditgate.New(creditgate.Deps{
		Coordinator: coord,
		Subjects:    fixedSubject{},
		Catalog:     catalog,
		Reserver:    reserver,
		Enabled:     cache.DeliveryEnabled,
		Authority:   func() bool { return cache.Ceiling() == billing.CeilingAuthority },
		// The bare plan formula, so the ceilings these tests assert on are
		// hand-checkable. The margin has its own tests in billingceiling.
		Ceiling:     billingceiling.Config{InputSafetyBasisPoints: billingceiling.NoInputSafetyMargin},
		MaxImages:   10,
		WebSearches: 5,
		MaxChoices:  opts.MaxChoices,
	}, log)

	gin.SetMode(gin.TestMode)
	// An UNBOUND rig keeps its organization id and loses its payer claim, which is
	// the identity auth emits once the active membership is gone.
	subjectClaim := testSubject
	if opts.Unbound {
		subjectClaim = ""
	}
	return &rig{
		peer: peer, srv: srv, gate: gate, attempts: attempts,
		cache: cache, breaker: breaker, coordinator: coord, engine: gin.New(),
		subjectClaim: subjectClaim,
	}
}

// memBreakerStore is an in-memory billingbreaker.Repository with the same
// semantics the Postgres one implements. The Postgres implementation's own
// constraints and write-once trigger are covered by the DB-backed migration
// suite.
type memBreakerStore struct {
	mu   sync.Mutex
	rows map[string]billingbreaker.State
}

func newMemBreakerStore() *memBreakerStore {
	return &memBreakerStore{rows: map[string]billingbreaker.State{}}
}

func (s *memBreakerStore) Trip(_ context.Context, k billingbreaker.Key, at time.Time, excess decimal.Decimal, reason string) (billingbreaker.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.rows[k.String()]
	if !ok {
		st = billingbreaker.State{Key: k, TrippedAt: at, LastOverageAt: at, Overages: 1,
			ExcessTotal: excess, Reason: reason}
	} else {
		st.LastOverageAt, st.Overages = at, st.Overages+1
		st.ExcessTotal = st.ExcessTotal.Add(excess)
		st.ClearedAt, st.ClearedBy = nil, nil
	}
	s.rows[k.String()] = st
	return st, nil
}

func (s *memBreakerStore) Get(_ context.Context, k billingbreaker.Key) (billingbreaker.State, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.rows[k.String()]
	return st, ok, nil
}

func (s *memBreakerStore) ListTripped(context.Context, int) ([]billingbreaker.State, error) {
	return nil, nil
}

func (s *memBreakerStore) Clear(_ context.Context, k billingbreaker.Key, at time.Time, by string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.rows[k.String()]
	if !ok || !st.Tripped() {
		return false, nil
	}
	st.ClearedAt, st.ClearedBy = &at, &by
	s.rows[k.String()] = st
	return true, nil
}

// allowAllLimits reserves nothing and refuses nothing: usage limits are a
// separate concern with their own tests, and a policy firing here would make
// every billing assertion depend on it.
type allowAllLimits struct{}

func (allowAllLimits) Reserve(context.Context, billingadmission.LimitReserveRequest) (billingadmission.LimitReservation, error) {
	return billingadmission.LimitReservation{Allowed: true}, nil
}
func (allowAllLimits) Cancel(context.Context, string) error { return nil }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

type uuidSource struct{}

func (uuidSource) NewUUID() uuid.UUID { return uuid.New() }

// fixedSubject answers the org-id -> subject translation with a DELIBERATELY
// WRONG subject, and that is the C1 pin applied to this whole suite at once.
//
// After C1 the payer is the signed `tokamak.billing.subject_id` claim and this
// port feeds nothing but the transition warning (gate.go unboundPayer). So every
// row test below charges the right wallet only if the CLAIM decided: if the
// translation ever gets back onto the payer path, the fake billing peer is asked
// about a subject it has never heard of and the suite fails loudly rather than
// subtly.
//
// Before C1 this fake returned testSubject and the resolver decided.
type fixedSubject struct{}

// resolverSubject is what the translation answers. It is a well-formed BS-2
// subject that no test's peer knows about.
const resolverSubject = "org_00000000000000ff"

func (fixedSubject) BillingSubject(_ context.Context, orgID int64) (string, error) {
	if orgID <= 0 {
		return "", fmt.Errorf("%w: the principal carries no organization id",
			billing.ErrSubjectUnresolvable)
	}
	return resolverSubject, nil
}

// mount registers a minimal producer that does exactly what the five real ones
// do around the gate: admit, render a refusal through the shared writer, and
// otherwise "contact the provider" inside Dispatch.
func (r *rig) mount(path string, build func(*gin.Context) creditgate.Request, contacted *bool) {
	r.engine.POST(path, func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{
				ID: 7, OrgID: testOrgID, Type: contract.PrincipalAPIKey,
				BillingSubjectID: r.subjectClaim,
			},
		})
		ticket, err := r.gate.Admit(c.Request.Context(), c, build(c))
		if err != nil {
			if creditgate.WriteAdmissionRefusal(c, err) {
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if dispatchErr := r.gate.Dispatch(c.Request.Context(), ticket,
			func(context.Context, uuid.UUID) error {
				if contacted != nil {
					*contacted = true
				}
				return nil
			}); dispatchErr != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": dispatchErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"execution_id": ticket.ExecutionID.String()})
	})
}

func (r *rig) post(t testing.TB, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
	r.engine.ServeHTTP(rec, req)
	return rec
}

// envelope is the one shape AZ-30 requires across all four dialects.
type envelope struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Billing struct {
		Code              string `json:"code"`
		Retryable         bool   `json:"retryable"`
		RetryAfterSeconds int    `json:"retry_after_seconds"`
		BalanceURL        string `json:"balance_url"`
		TopUpURL          string `json:"top_up_url"`
	} `json:"billing"`
}

func decode(t testing.TB, rec *httptest.ResponseRecorder) envelope {
	t.Helper()
	var env envelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
	return env
}

// chatRequest is the shape the chat producer builds.
func chatRequest(model string) func(*gin.Context) creditgate.Request {
	return dialectRequest("POST", "/v1/chat/completions", billingceiling.DialectOpenAIChat, model)
}

// dialectRequest is the shape a route-mounted producer builds, keyed on its own
// classification so a producer cannot borrow another's.
func dialectRequest(method, path string, dialect billingceiling.Dialect, model string) func(*gin.Context) creditgate.Request {
	return func(*gin.Context) creditgate.Request {
		return creditgate.Request{
			Classification: billingroute.MustLookup(method, path),
			Dialect:        dialect,
			ModelKey:       model,
			ProviderKey:    "anthropic",
			Units:          billingceiling.Units{InputTokens: 1000, Requests: 1},
			Limit: billingadmission.LimitReserveRequest{
				UserID: 7, Provider: "anthropic", Model: model, Source: "proxy",
				EstimatedInputToks: 1000, EstimatedOutputToks: 4096,
			},
		}
	}
}

// producerRequest is the shape a producer with no route of its own builds —
// passthrough is the only one, and MustLookupProducer is how it is found.
func producerRequest(p billingroute.Producer, dialect billingceiling.Dialect, model string) func(*gin.Context) creditgate.Request {
	return func(*gin.Context) creditgate.Request {
		return creditgate.Request{
			Classification: billingroute.MustLookupProducer(p),
			Dialect:        dialect,
			ModelKey:       model,
			ProviderKey:    "anthropic",
			Units:          billingceiling.Units{InputTokens: 1000, Requests: 1},
			Limit: billingadmission.LimitReserveRequest{
				UserID: 7, Provider: "anthropic", Model: model, Source: "passthrough",
			},
		}
	}
}

// imageRequest is the shape the image producer builds: an image count rather than
// an output-token bound.
func imageRequest(p billingroute.Producer) func(*gin.Context) creditgate.Request {
	return func(*gin.Context) creditgate.Request {
		return creditgate.Request{
			Classification: billingroute.MustLookupProducer(p),
			Dialect:        billingceiling.DialectImages,
			ModelKey:       imageModel,
			ProviderKey:    "image",
			Units:          billingceiling.Units{InputTokens: 25, Images: 2, Requests: 1},
			Limit: billingadmission.LimitReserveRequest{
				UserID: 7, Provider: "image", Model: imageModel, Source: "image",
			},
		}
	}
}

// setPrincipal stamps the ordinary BOUND identity: a numeric organization for
// scope and analytics (PB-8), plus the signed payer claim the gate bills on
// (BS-3/PB-9). The two are different ids on purpose and neither is derived from
// the other.
func setPrincipal(c *gin.Context) {
	setPrincipalWithSubject(c, testSubject)
}

// setPrincipalWithSubject is setPrincipal with the payer claim spelled out, so a
// test can drive the identity auth emits for a caller who is no longer an
// admissible payer for their active org: an organization id and NO subject.
func setPrincipalWithSubject(c *gin.Context, subject string) {
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{
			ID: 7, OrgID: testOrgID, Type: contract.PrincipalAPIKey,
			BillingSubjectID: subject,
		},
	})
}

func decodeInto(raw []byte, v any) error { return json.Unmarshal(raw, v) }

func mustDecimal(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func breakerKeyFor(pricingVersion string) billingbreaker.Key {
	return billingbreaker.Key{
		Producer:       billingroute.ProducerChatCompletions,
		Provider:       "anthropic",
		PricingVersion: pricingVersion,
	}
}

func buildRigUnbound(t *testing.T, peer *billingPeer, ceiling billing.ModeCeiling) *rig {
	return buildRigWith(t, peer, ceiling, rigOpts{Unbound: true})
}

func buildRigWithBreaker(t *testing.T, peer *billingPeer, ceiling billing.ModeCeiling) *rig {
	return buildRigWith(t, peer, ceiling, rigOpts{WithBreaker: true})
}

func buildRigWithCaps(t *testing.T, peer *billingPeer, cfg billingadmission.Config) *rig {
	return buildRigWith(t, peer, billing.CeilingAuthority, rigOpts{WithExposure: true, Caps: cfg})
}
