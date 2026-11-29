package creditgate_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/infra/billing"
)

// ── The p99 pre-flight budget (plan §4.3, C1 gate) ─────────────────────────
//
// Plan §4.3 states the budget as a SHAPE rather than a number: "pre-flight = one
// billing RTT + one core INSERT (the path already writes limit reservations);
// measured p99 gates in C1/C2". A latency number measured on a laptop against an
// httptest server is not a production p99 and pretending otherwise would be
// worse than measuring nothing, so what is asserted here is the shape, plus a
// wall-clock ceiling generous enough to be meaningful only as a regression alarm.
//
// THE THREE BOUNDS, and why each is the one that matters:
//
//  1. THE DEFAULT DEPLOYMENT PAYS NOTHING. With the DISABLED ceiling the gate
//     performs one predicate call and one UUID mint: no peer, no catalog read, no
//     row. Documented budget: under 20µs per admission, which is ~2 orders of
//     magnitude of headroom over the measured cost and would only fail if
//     someone added I/O to that path.
//
//  2. ONE BILLING RTT PER ADMISSION, NOT TWO. The activation state and the status
//     lease come from ONE cached snapshot, so an enforcing admission makes exactly
//     one Authorize call and — after the first request warms the cache — zero
//     status calls. That is the assertion that keeps §4.3's stated shape true; a
//     refactor that split the status read back out would double the pre-flight
//     cost of every free request and this test is what would catch it.
//
//  3. THE CACHE ACTUALLY CACHES. N requests must not produce N status reads. This
//     is asserted as a RATIO rather than a latency, because it is the property
//     that determines the p99 rather than the mean: a cache that missed on every
//     hundredth request would look fine in an average and put a full RTT into the
//     tail.
//
// Latencies are reported by the benchmarks below for a human to read; the test
// gates on the counts, which are deterministic.

// budgetPerBypassedAdmission is the documented wall-clock ceiling for the
// pre-billing path. It is deliberately loose: the point is to fail if the branch
// grows a database read or an HTTP call, not to measure a machine.
const budgetPerBypassedAdmission = 20 * time.Microsecond

// TestBudget_DisabledCeilingCostsAlmostNothing pins bound (1).
//
// It measures the GATE, not the gin round trip, by calling Admit directly against
// a request context: the surrounding HTTP machinery costs an order of magnitude
// more than the gate does, so including it would make the budget a measurement of
// gin and would not fail if the gate grew a database read.
func TestBudget_DisabledCeilingCostsAlmostNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("timing-sensitive; run without -short")
	}
	r := buildRig(t, newPeer(), billing.CeilingDisabled)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader("{}"))
	setPrincipal(c)
	build := chatRequest(paidModel)
	ctx := context.Background()

	// One warm-up so the first call's lazily-initialised structures are not in the
	// measured window.
	_, err := r.gate.Admit(ctx, c, build(c))
	require.NoError(t, err)

	const n = 20000
	start := time.Now()
	for i := 0; i < n; i++ {
		ticket, admitErr := r.gate.Admit(ctx, c, build(c))
		if admitErr != nil || !ticket.Bypassed() {
			require.NoError(t, admitErr)
			require.True(t, ticket.Bypassed())
		}
	}
	perAdmission := time.Since(start) / n

	require.Zero(t, r.peer.statuses, "the DISABLED ceiling must contact no peer")
	require.Zero(t, r.peer.authorizes)
	require.Empty(t, r.attempts.all(), "and write no rows")

	t.Logf("bypassed admission: %s per call over %d calls (gate only)", perAdmission, n)
	require.Lessf(t, perAdmission, budgetPerBypassedAdmission,
		"the pre-billing admission path has grown expensive: %s per call against the "+
			"documented budget of %s. That budget is not a performance target — it is two "+
			"orders of magnitude above the cost of a predicate call and a UUID mint, so "+
			"exceeding it means I/O was added to the path a deployment with billing switched "+
			"off must not pay for", perAdmission, budgetPerBypassedAdmission)
}

// TestBudget_OneBillingRTTPerAdmission pins bounds (2) and (3).
func TestBudget_OneBillingRTTPerAdmission(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	r.mount("/chat", chatRequest(paidModel), nil)

	const n = 50
	for i := 0; i < n; i++ {
		require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	}

	require.Equal(t, n, r.peer.authorizes,
		"one Authorize per admission — that is the RTT §4.3 budgets for")
	require.Equalf(t, 1, r.peer.statuses,
		"%d admissions must share ONE status read: the activation state and the status "+
			"lease come from one snapshot, and splitting them would double the pre-flight "+
			"cost of every free request", n)

	hits, verifies := r.cache.Stats()
	require.Equal(t, uint64(1), verifies, "one synchronous verification")
	require.Equal(t, uint64(n-1), hits, "and n-1 cache hits")
}

// TestBudget_FreeAdmissionMakesNoBillingCallAtAll is the free path's own budget.
// A free model needs no hold, so after the cache is warm it costs one core INSERT
// and nothing else — which is the whole reason ADR-0001 §10 leases exist.
func TestBudget_FreeAdmissionMakesNoBillingCallAtAll(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	r.mount("/chat", chatRequest(freeModel), nil)

	const n = 25
	for i := 0; i < n; i++ {
		require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	}
	require.Zero(t, r.peer.authorizes, "a free admission takes no hold")
	require.Equal(t, 1, r.peer.statuses, "and one status read serves them all")
	require.Len(t, r.attempts.all(), n, "each one is still an observation attempt")
}

// BenchmarkAdmission_Bypassed reports the pre-billing path's cost: what a
// deployment that has never enabled billing pays for the gate being compiled in.
func BenchmarkAdmission_Bypassed(b *testing.B) {
	r := buildRig(b, newPeer(), billing.CeilingDisabled)
	r.mount("/chat", chatRequest(paidModel), nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rec := r.post(b, "/chat"); rec.Code != http.StatusOK {
			b.Fatalf("status %d", rec.Code)
		}
	}
}

// BenchmarkAdmission_Enforced reports the enforcing path's cost including the
// billing RTT — which is a LOCAL httptest round trip, so the absolute number is
// not a production p99. The useful signal is its ratio to the bypassed benchmark:
// that ratio is the cost billing adds to the pre-flight, and §4.3's budget is a
// statement about the shape of that cost (one RTT plus one INSERT) rather than
// about a millisecond count.
func BenchmarkAdmission_Enforced(b *testing.B) {
	r := buildRig(b, newPeer(), billing.CeilingAuthority)
	r.mount("/chat", chatRequest(paidModel), nil)

	// Warm the activation cache, so the benchmark measures the steady state rather
	// than the first request's extra RTT.
	r.post(b, "/chat")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rec := r.post(b, "/chat"); rec.Code != http.StatusOK {
			b.Fatalf("status %d", rec.Code)
		}
	}
}

// BenchmarkAdmission_FreeStatusApproved reports the free path, which after the
// first request makes NO billing call at all — the property §10's leases exist to
// buy.
func BenchmarkAdmission_FreeStatusApproved(b *testing.B) {
	r := buildRig(b, newPeer(), billing.CeilingAuthority)
	r.mount("/chat", chatRequest(freeModel), nil)
	r.post(b, "/chat")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rec := r.post(b, "/chat"); rec.Code != http.StatusOK {
			b.Fatalf("status %d", rec.Code)
		}
	}
}
