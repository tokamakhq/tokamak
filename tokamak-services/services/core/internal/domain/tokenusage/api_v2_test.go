package tokenusage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// keyDetailFakeRepo answers the three reads GetMyKeyDetail makes with canned
// rows so the service's decoration of them can be checked without a database.
type keyDetailFakeRepo struct {
	Repository
	rows []*TokenUsage
}

func (f *keyDetailFakeRepo) GetUserKeyTotals(context.Context, string, string, time.Time, time.Time) (KeyUsageSummary, error) {
	return KeyUsageSummary{}, nil
}

func (f *keyDetailFakeRepo) GetActivityPoints(context.Context, ActivityFilter) ([]ActivityPoint, error) {
	return nil, nil
}

func (f *keyDetailFakeRepo) ListUserRequests(context.Context, RequestFilter) ([]*TokenUsage, error) {
	return f.rows, nil
}

// billingStatusFakeResolver is the billing_attempts join, canned. A nil err
// answers from statuses; a non-nil one is the transient outage.
type billingStatusFakeResolver struct {
	statuses map[string]string
	err      error
	asked    []string
}

func (r *billingStatusFakeResolver) BillingStatuses(_ context.Context, ids []string) (map[string]string, error) {
	r.asked = append(r.asked, ids...)
	if r.err != nil {
		return nil, r.err
	}
	return r.statuses, nil
}

func strPtr(s string) *string { return &s }

// TestGetMyKeyDetailAnnotatesBillingStatusLikeItsSiblings. GenerationFromRow
// starts every row at not_billed, and GetMyKeyDetail built its RecentRequests
// without the billing_attempts join GetMyGeneration and ListMyRequests apply —
// so GET /v1/usage/me/keys/:apiKeyId reported every charged generation on the
// key as free while /v1/usage/me/requests showed the same rows as captured.
func TestGetMyKeyDetailAnnotatesBillingStatusLikeItsSiblings(t *testing.T) {
	repo := &keyDetailFakeRepo{rows: []*TokenUsage{
		{ID: 1, ExecutionID: strPtr("exec-captured"), Model: "gpt-5"},
		{ID: 2, ExecutionID: strPtr("exec-no-attempt"), Model: "gpt-5"},
		{ID: 3, Model: "gpt-5"}, // pre-C0 row: no execution id, nothing to join
	}}
	resolver := &billingStatusFakeResolver{statuses: map[string]string{"exec-captured": "captured"}}
	svc := NewService(repo)
	svc.SetBillingStatusResolver(resolver)

	detail, err := svc.GetMyKeyDetail(context.Background(), "u1", "key-1", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("GetMyKeyDetail: %v", err)
	}
	if len(resolver.asked) != 2 {
		t.Fatalf("the resolver was asked about %v, want the two rows that carry an execution id", resolver.asked)
	}
	// The same shape ListMyRequests produces for the same rows, so the two
	// surfaces cannot disagree about one generation.
	want := map[int64]string{1: "captured", 2: BillingStatusNotBilled, 3: BillingStatusNotBilled}
	for _, g := range detail.RecentRequests {
		if g.BillingStatus != want[g.ID] {
			t.Errorf("row %d billing_status = %q, want %q", g.ID, g.BillingStatus, want[g.ID])
		}
	}
	if len(detail.RecentRequests) != len(want) {
		t.Errorf("RecentRequests has %d rows, want %d", len(detail.RecentRequests), len(want))
	}
}

// TestGetMyKeyDetailServesUnknownWhenTheBillingLookupFails mirrors the
// sibling rule: the decoration never fails the listing, and a failed join is
// `unknown`, not the positive claim `not_billed`.
func TestGetMyKeyDetailServesUnknownWhenTheBillingLookupFails(t *testing.T) {
	repo := &keyDetailFakeRepo{rows: []*TokenUsage{
		{ID: 1, ExecutionID: strPtr("exec-captured"), Model: "gpt-5"},
		{ID: 3, Model: "gpt-5"},
	}}
	svc := NewService(repo)
	svc.SetBillingStatusResolver(&billingStatusFakeResolver{err: errors.New("statement timeout")})

	detail, err := svc.GetMyKeyDetail(context.Background(), "u1", "key-1", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("GetMyKeyDetail must not fail on the billing decoration: %v", err)
	}
	want := map[int64]string{1: BillingStatusUnknown, 3: BillingStatusNotBilled}
	for _, g := range detail.RecentRequests {
		if g.BillingStatus != want[g.ID] {
			t.Errorf("row %d billing_status = %q, want %q", g.ID, g.BillingStatus, want[g.ID])
		}
	}
}
