package budgetalerts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/usagelimits"
)

type fakeRepo struct {
	pending       []Pending
	recipients    []Recipient
	recipientsErr error
	recorded      []Delivery
	completed     map[int64]string
	retried       map[int64]int
	// renewals counts Renew calls; lostAfter, when > 0, makes the renewal
	// with that number (and every later one) find the lease taken over.
	renewals  int
	lostAfter int
}

func (f *fakeRepo) ClaimDue(context.Context, time.Time, time.Time, int) ([]Pending, error) {
	out := f.pending
	f.pending = nil
	return out, nil
}
func (f *fakeRepo) Renew(context.Context, int64, time.Time, time.Time) (bool, error) {
	f.renewals++
	return f.lostAfter == 0 || f.renewals < f.lostAfter, nil
}
func (f *fakeRepo) Recipients(context.Context, Pending) ([]Recipient, error) {
	return f.recipients, f.recipientsErr
}
func (f *fakeRepo) RecordDeliveries(_ context.Context, _ int64, d []Delivery) error {
	f.recorded = append(f.recorded, d...)
	return nil
}
func (f *fakeRepo) Complete(_ context.Context, id int64, status string, _ time.Time) error {
	f.completed[id] = status
	return nil
}
func (f *fakeRepo) Retry(_ context.Context, id int64, attempts int, _ time.Time, _ string) error {
	f.retried[id] = attempts
	return nil
}
func (f *fakeRepo) ListEvents(context.Context, int64, int) ([]EventView, error) { return nil, nil }

type fakeMailer struct {
	sent []Message
	fail map[string]bool
}

func (m *fakeMailer) Send(_ context.Context, msg Message) error {
	if m.fail[msg.To] {
		return errors.New("550 mailbox unavailable")
	}
	m.sent = append(m.sent, msg)
	return nil
}

func pending() Pending {
	name := "Opus research"
	seven := 7
	limit := decimal.NewFromInt(600)
	return Pending{OutboxID: 1, Policy: usagelimits.Policy{ID: 9, Name: &name, WindowKind: usagelimits.WindowRolling, RollingDays: &seven, TimeZone: "Asia/Ho_Chi_Minh", LimitUSD: &limit, EnforcementMode: usagelimits.EnforcementBlock},
		Event:     usagelimits.Event{Threshold: 80, Dimension: usagelimits.DimensionUSD, Used: decimal.RequireFromString("480.5"), Limit: limit, SubjectKey: usagelimits.SharedSubjectKey, PeriodEnd: time.Date(2026, 9, 28, 17, 0, 0, 0, time.UTC)},
		ScopeName: "team Robot Control", OrganizationName: "Acme"}
}

func TestDispatchSendsRecordsAndRetriesOnlyFailures(t *testing.T) {
	repo := &fakeRepo{pending: []Pending{pending()}, recipients: []Recipient{{Email: "owner@corp.test"}, {Email: "bounce@corp.test"}}, completed: map[int64]string{}, retried: map[int64]int{}}
	mailer := &fakeMailer{fail: map[string]bool{"bounce@corp.test": true}}
	svc := NewService(repo, mailer, "https://app.example.com/", zerolog.Nop())
	n, err := svc.DispatchOnce(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("dispatch %d %v", n, err)
	}
	if len(mailer.sent) != 1 || mailer.sent[0].To != "owner@corp.test" {
		t.Fatalf("sent %+v", mailer.sent)
	}
	if len(repo.recorded) != 2 || repo.recorded[0].Status != StatusSent || repo.recorded[1].Status != StatusFailed || repo.recorded[1].Error == "" {
		t.Fatalf("recorded %+v", repo.recorded)
	}
	if repo.retried[1] != 1 || repo.completed[1] != "" {
		t.Fatalf("a failed recipient retries the row: retried %v completed %v", repo.retried, repo.completed)
	}
}

func TestDispatchWithoutEmailRecordsSkipped(t *testing.T) {
	repo := &fakeRepo{pending: []Pending{pending()}, recipients: []Recipient{{Email: "owner@corp.test"}}, completed: map[int64]string{}, retried: map[int64]int{}}
	svc := NewService(repo, nil, "", zerolog.Nop())
	if _, err := svc.DispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.recorded) != 1 || repo.recorded[0].Status != StatusSkipped || repo.completed[1] != "delivered" {
		t.Fatalf("recorded %+v completed %v", repo.recorded, repo.completed)
	}
}

func TestRenderNamesTheBudgetAmountsAndRelease(t *testing.T) {
	msg := Render(pending(), "https://app.example.com")
	if msg.Subject != `[Tokamak] Budget "Opus research" reached 80%` {
		t.Fatalf("subject %q", msg.Subject)
	}
	for _, want := range []string{
		`"Opus research" (team Robot Control) in Acme has used 80%`,
		"Used: $480.50 of $600.00",
		"Period: rolling 7 days (Asia/Ho_Chi_Minh)",
		"released at Tue 29 Sep 2026 00:00 +07",
		"At 100% requests this budget covers are refused",
		"https://app.example.com/admin/organization/limits?policy=9",
	} {
		if !strings.Contains(msg.Body, want) {
			t.Fatalf("body lacks %q:\n%s", want, msg.Body)
		}
	}
}

func TestDispatchGivesUpAfterMaxAttemptsWhateverFailed(t *testing.T) {
	p := pending()
	p.Attempts = MaxAttempts - 1
	repo := &fakeRepo{pending: []Pending{p}, recipientsErr: errors.New("team deleted"), completed: map[int64]string{}, retried: map[int64]int{}}
	svc := NewService(repo, &fakeMailer{}, "", zerolog.Nop())
	if _, err := svc.DispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if repo.completed[1] != "failed" || repo.retried[1] != 0 {
		t.Fatalf("a row whose recipient lookup keeps failing is closed as failed: completed %v retried %v", repo.completed, repo.retried)
	}
}

func TestDispatchWithNoRecipientsSaysSo(t *testing.T) {
	repo := &fakeRepo{pending: []Pending{pending()}, completed: map[int64]string{}, retried: map[int64]int{}}
	svc := NewService(repo, &fakeMailer{}, "", zerolog.Nop())
	if _, err := svc.DispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.recorded) != 1 || repo.recorded[0].Status != StatusSkipped || !strings.Contains(repo.recorded[0].Error, "no one to notify") || repo.completed[1] != "delivered" {
		t.Fatalf("recorded %+v completed %v", repo.recorded, repo.completed)
	}
}

func TestDispatchRenewsTheLeaseBeforeEverySend(t *testing.T) {
	repo := &fakeRepo{pending: []Pending{pending()}, recipients: []Recipient{{Email: "owner@corp.test"}, {Email: "member@corp.test"}}, completed: map[int64]string{}, retried: map[int64]int{}}
	mailer := &fakeMailer{}
	_, err := NewService(repo, mailer, "", zerolog.Nop()).DispatchOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Once before reading the recipients, then once per send.
	if repo.renewals != 3 || len(mailer.sent) != 2 || repo.completed[1] != "delivered" {
		t.Fatalf("renewals=%d sent=%d completed=%v", repo.renewals, len(mailer.sent), repo.completed)
	}
}

func TestDispatchLeavesARowItNoLongerHolds(t *testing.T) {
	repo := &fakeRepo{pending: []Pending{pending()}, recipients: []Recipient{{Email: "owner@corp.test"}}, completed: map[int64]string{}, retried: map[int64]int{}, lostAfter: 1}
	mailer := &fakeMailer{}
	if _, err := NewService(repo, mailer, "", zerolog.Nop()).DispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The lease lapsed while earlier rows were delivered and another
	// dispatcher claimed it: this one sends nothing and does not reschedule.
	if len(mailer.sent) != 0 || len(repo.recorded) != 0 || len(repo.completed) != 0 || len(repo.retried) != 0 {
		t.Fatalf("sent=%d recorded=%d completed=%v retried=%v", len(mailer.sent), len(repo.recorded), repo.completed, repo.retried)
	}
}

func TestDispatchStopsMidRowWhenTheLeaseIsTakenOver(t *testing.T) {
	// Renewal 1 (recipients) and 2 (first send) hold; 3 (second send) finds
	// the row claimed by another dispatcher.
	repo := &fakeRepo{pending: []Pending{pending()}, recipients: []Recipient{{Email: "a@corp.test"}, {Email: "b@corp.test"}, {Email: "c@corp.test"}}, completed: map[int64]string{}, retried: map[int64]int{}, lostAfter: 3}
	mailer := &fakeMailer{}
	if _, err := NewService(repo, mailer, "", zerolog.Nop()).DispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(mailer.sent) != 1 || mailer.sent[0].To != "a@corp.test" {
		t.Fatalf("sent %v, want only a@corp.test", mailer.sent)
	}
	// The one send is recorded, so the new holder skips a@ and reaches b@, c@.
	if len(repo.recorded) != 1 || repo.recorded[0].Status != StatusSent || len(repo.completed) != 0 || len(repo.retried) != 0 {
		t.Fatalf("recorded=%v completed=%v retried=%v", repo.recorded, repo.completed, repo.retried)
	}
}
