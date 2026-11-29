package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// listStore is a partial billing.DepositStore.
//
// The embedded nil interface supplies every method this surface does not call,
// so the fake states exactly which behaviour the test is about. Any OTHER method
// the handler starts calling panics with a nil-pointer rather than silently
// returning a zero value — which is what makes the fake a specification instead
// of a stub.
type listStore struct {
	billing.DepositStore
	deposits []billing.Deposit
	seen     []billing.DepositHistoryQuery
	err      error
}

func (s *listStore) ListDepositsBySubject(
	_ context.Context, q billing.DepositHistoryQuery) ([]billing.Deposit, error) {
	s.seen = append(s.seen, q)
	if s.err != nil {
		return nil, s.err
	}
	out := make([]billing.Deposit, 0, len(s.deposits))
	for _, d := range s.deposits {
		if d.SubjectID != q.SubjectID {
			continue
		}
		if !q.Before.IsZero() &&
			!d.CreatedAt.Before(q.Before) &&
			(!d.CreatedAt.Equal(q.Before) || d.DepositID >= q.BeforeID) {
			continue
		}
		out = append(out, d)
		if len(out) == q.PageSize() {
			break
		}
	}
	return out, nil
}

func depositFixture(subject, id string, at time.Time) billing.Deposit {
	return billing.Deposit{
		DepositID:     id,
		SubjectID:     subject,
		PaymentStatus: billing.PaymentSucceeded,
		Quote: billing.FeeQuote{
			ScheduleID: "fs_1", Currency: "USD",
			PrincipalMinor: 500, FeeMinor: 80, GrossMinor: 580,
			PrincipalAmount: money.MustParse("5"), QuotedAt: at,
		},
		CreditedPrincipal: money.MustParse("5"),
		CreditedAt:        &at,
		CreatedAt:         at,
		UpdatedAt:         at,
	}
}

func listEnv(t *testing.T, store *listStore) env {
	t.Helper()
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")
	jwksURL, priv := jwksFixture(t)
	cfg := baseValidConfig()
	cfg.DelegationJWKSURL = jwksURL
	cfg.DelegationAudience = "tokamak-billing"
	cfg.Stripe.SecretKey = "sk_test_abc"
	cfg.Stripe.Band = "test"
	router, err := NewRouterWithDeposits(context.Background(), cfg, nil, &depositWiring{
		api: &DepositAPI{Store: store, SubjectResolver: &SubjectResolver{}},
		ops: &OpsAPI{},
	})
	if err != nil {
		t.Fatalf("build router: %v", err)
	}
	return env{router: router, priv: priv}
}

// TestDepositListIsScopedToTheTokensSubject.
//
// The list is the one billing read whose SIZE a caller can influence, so it is
// also the one where an unscoped query would be least likely to be noticed: a
// leak here looks like a long page, not like an error. The subject therefore
// comes off the verified token and there is no request parameter that could
// carry another one.
func TestDepositListIsScopedToTheTokensSubject(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	store := &listStore{deposits: []billing.Deposit{
		depositFixture("org_00000000000000aa", "11111111-1111-1111-1111-111111111111", at),
		depositFixture("org_00000000000000bb", "22222222-2222-2222-2222-222222222222", at),
	}}
	e := listEnv(t, store)

	// Even asked for another org explicitly, the answer is this token's.
	rr := e.call(t, http.MethodGet,
		"/v1/billing/deposits?org=org_00000000000000bb&subject_id=org_00000000000000bb&wallet_id=org_00000000000000bb",
		e.gatewayToken(t, "org_00000000000000aa", 7), "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if len(store.seen) != 1 || store.seen[0].SubjectID != "org_00000000000000aa" {
		t.Fatalf("store was asked for %+v; the subject must come from the token", store.seen)
	}

	var body struct {
		Deposits []map[string]any `json:"deposits"`
		Next     map[string]any   `json:"next"`
		PageSize int              `json:"page_size"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Deposits) != 1 {
		t.Fatalf("got %d deposits, want only this org's", len(body.Deposits))
	}
	if body.Deposits[0]["deposit_id"] != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("wrong deposit: %v", body.Deposits[0])
	}
	if body.Next != nil {
		t.Errorf("a short page must not advertise a cursor: %v", body.Next)
	}
	if body.PageSize != billing.DefaultDepositHistoryPage {
		t.Errorf("page_size = %d, want %d", body.PageSize, billing.DefaultDepositHistoryPage)
	}
}

// TestDepositListIsSupportGrade.
//
// The point of the endpoint is a history a support engineer can act on, so the
// row has to carry WHY a purchase's credit is gone — a refund and a chargeback
// are different events with different remedies, and a screen that shows only a
// status cannot tell them apart.
func TestDepositListIsSupportGrade(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	d := depositFixture("org_00000000000000aa", "11111111-1111-1111-1111-111111111111", at)
	d.RefundedTotal = money.MustParse("2")
	d.ReversedTotal = money.MustParse("1")
	store := &listStore{deposits: []billing.Deposit{d}}
	e := listEnv(t, store)

	rr := e.call(t, http.MethodGet, "/v1/billing/deposits", e.gatewayToken(t, "org_00000000000000aa", 7), "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Deposits []map[string]any `json:"deposits"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	row := body.Deposits[0]
	for _, field := range []string{
		"deposit_id", "status", "payment_status", "credited_principal",
		"debt_repaid_amount", "refunded_total", "reversed_total",
		"reversal_compensated_total", "reversible_exposure", "quote",
		"created_at", "updated_at",
	} {
		if _, ok := row[field]; !ok {
			t.Errorf("the list row is missing %q; support needs the same shape the "+
				"single read publishes", field)
		}
	}
	if row["refunded_total"] == row["reversed_total"] {
		t.Error("a refund and a chargeback must stay separate figures")
	}
	// The ops-only bookkeeping stays off the caller's surface.
	for _, leaked := range []string{"reconcile_attempts", "next_reconcile_at", "parked_at",
		"callback_token_hash", "wallet_id"} {
		if _, ok := row[leaked]; ok {
			t.Errorf("%q is operator bookkeeping and must not reach a caller", leaked)
		}
	}
}

// TestDepositListCursorIsWholeOrRefused.
//
// Half a keyset silently restarts the page from the newest row, and a customer
// paging through a purchase history would see it repeat. That reads exactly like
// the double-charge this endpoint exists to let them rule out, so it is refused
// rather than interpreted.
func TestDepositListCursorIsWholeOrRefused(t *testing.T) {
	e := listEnv(t, &listStore{})
	tok := e.gatewayToken(t, "org_00000000000000aa", 7)

	for _, q := range []string{
		"?before=2026-05-01T12:00:00Z",
		"?before_id=11111111-1111-1111-1111-111111111111",
	} {
		rr := e.call(t, http.MethodGet, "/v1/billing/deposits"+q, tok, "")
		if rr.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want 422 (the surface's invalid_request status)", q, rr.Code)
		}
		if !strings.Contains(rr.Body.String(), "one cursor") {
			t.Errorf("%s: the refusal should say why: %s", q, rr.Body.String())
		}
	}

	rr := e.call(t, http.MethodGet,
		"/v1/billing/deposits?before=yesterday&before_id=11111111-1111-1111-1111-111111111111",
		tok, "")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("a malformed timestamp: status = %d, want 422 (the surface's invalid_request status)", rr.Code)
	}

	rr = e.call(t, http.MethodGet, "/v1/billing/deposits?limit=0", tok, "")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("limit=0: status = %d, want 422 (the surface's invalid_request status)", rr.Code)
	}
}

// TestDepositListPagesWithoutRepeatingOrSkipping.
//
// The tie-break on deposit_id is the whole reason the cursor carries two fields:
// created_at is not unique, and two purchases in the same instant would either
// repeat forever or lose one depending on which side of the comparison they fell.
func TestDepositListPagesWithoutRepeatingOrSkipping(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var fixtures []billing.Deposit
	for i := 0; i < 4; i++ {
		// All FOUR share one timestamp on purpose.
		fixtures = append(fixtures,
			depositFixture("org_00000000000000aa", fmt.Sprintf("0000000%d-0000-0000-0000-000000000000", i), at))
	}
	// Newest-first is what the store returns; the fake preserves the given order.
	for i, j := 0, len(fixtures)-1; i < j; i, j = i+1, j-1 {
		fixtures[i], fixtures[j] = fixtures[j], fixtures[i]
	}
	store := &listStore{deposits: fixtures}
	e := listEnv(t, store)
	tok := e.gatewayToken(t, "org_00000000000000aa", 7)

	seen := map[string]int{}
	path := "/v1/billing/deposits?limit=2"
	for page := 0; page < 5; page++ {
		rr := e.call(t, http.MethodGet, path, tok, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("page %d: status %d body %s", page, rr.Code, rr.Body.String())
		}
		var body struct {
			Deposits []struct {
				DepositID string `json:"deposit_id"`
			} `json:"deposits"`
			Next *struct {
				Before   string `json:"before"`
				BeforeID string `json:"before_id"`
			} `json:"next"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, d := range body.Deposits {
			seen[d.DepositID]++
		}
		if body.Next == nil {
			break
		}
		path = "/v1/billing/deposits?limit=2&before=" + body.Next.Before +
			"&before_id=" + body.Next.BeforeID
	}

	if len(seen) != 4 {
		t.Fatalf("paged over %d distinct deposits, want 4: %v", len(seen), seen)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("deposit %s appeared %d times; a keyset must not repeat a row", id, n)
		}
	}
}

// TestDepositListNeedsAVerifiedSubject pins that the surface is not reachable
// with a token carrying no billing subject: a missing subject is a provisioning
// answer, never a guess at an org.
func TestDepositListNeedsAVerifiedSubject(t *testing.T) {
	store := &listStore{}
	e := listEnv(t, store)

	rr := e.call(t, http.MethodGet, "/v1/billing/deposits", e.gatewayToken(t, "", 7), "")
	if rr.Code == http.StatusOK {
		t.Fatalf("a token with no billing subject must not list anything: %s", rr.Body.String())
	}
	if len(store.seen) != 0 {
		t.Errorf("the store must not be queried at all: %+v", store.seen)
	}

	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/billing/deposits", nil)
	e.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", rr.Code)
	}
}
