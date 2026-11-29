// Package budgetalerts delivers budget threshold alerts.
//
// Settlement decides that a budget crossed a threshold and, in the same
// transaction, writes a budget_events row and a notification_outbox row
// (usagelimitsrepo). This package drains that outbox: it resolves who should
// hear about the event, renders one message, sends it through each configured
// channel — email today — and records every attempt in notification_deliveries,
// the delivery log the budget page shows. With no mail transport configured
// the attempt is recorded as skipped, so the log still says what happened.
package budgetalerts

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/notificationwebhook"
	"tokamak/core/internal/domain/usagelimits"
)

// Delivery statuses written to notification_deliveries.
const (
	StatusSent    = "sent"
	StatusFailed  = "failed"
	StatusSkipped = "skipped"
)

// ChannelEmail is the one channel today.
const ChannelEmail = "email"

// MaxAttempts bounds retries of an outbox row whose sends keep failing.
const MaxAttempts = 6

// leaseDuration is how long a claimed row stays hidden from other
// dispatchers. The dispatcher renews it before each send, so it only has to
// outlast one SMTP attempt (10 s), not a whole batch.
const leaseDuration = 5 * time.Minute

// Pending is one claimed outbox row with everything a message needs.
type Pending struct {
	OutboxID int64
	Attempts int
	// LeaseUntil is the lease this dispatcher holds on the row: the
	// next_attempt_at it set. Renew compares against it, so a dispatcher whose
	// lease lapsed and was taken over finds out instead of sending again.
	LeaseUntil time.Time

	Event            usagelimits.Event
	Policy           usagelimits.Policy
	OrganizationName string
	// ScopeName is the organization, team or member the budget belongs to.
	ScopeName string
}

// Recipient is one address to notify, and why.
type Recipient struct {
	Email string
	// Reason is "manager" (manages the organization's budgets) or "member"
	// (subject to the budget).
	Reason string
}

// Delivery is one attempt to reach one recipient.
type Delivery struct {
	Channel   string    `json:"channel"`
	Recipient string    `json:"recipient"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
	At        time.Time `json:"attempted_at"`
}

// EventView is an event with its delivery log, for the budget page.
type EventView struct {
	usagelimits.Event
	Deliveries []Delivery `json:"deliveries"`
}

// Repository is the persistence the dispatcher needs.
type Repository interface {
	// ClaimDue leases up to limit due outbox rows until leaseUntil, so two
	// dispatchers never work the same row.
	ClaimDue(ctx context.Context, now, leaseUntil time.Time, limit int) ([]Pending, error)
	// Renew extends the lease on a row from held to until, and reports false
	// when the row is no longer held at held: another dispatcher claimed it
	// after the lease lapsed, or it is no longer pending.
	Renew(ctx context.Context, outboxID int64, held, until time.Time) (bool, error)
	// Recipients lists who should hear about p, excluding addresses a previous
	// attempt already reached.
	Recipients(ctx context.Context, p Pending) ([]Recipient, error)
	RecordDeliveries(ctx context.Context, outboxID int64, deliveries []Delivery) error
	Complete(ctx context.Context, outboxID int64, status string, now time.Time) error
	Retry(ctx context.Context, outboxID int64, attempts int, next time.Time, lastErr string) error
	ListEvents(ctx context.Context, policyID int64, limit int) ([]EventView, error)
}

// Message is one rendered email.
type Message struct {
	To      string
	Subject string
	Body    string
}

// Mailer sends one message. A nil Mailer means email is not configured.
type Mailer interface {
	Send(ctx context.Context, msg Message) error
}

type Service struct {
	Webhooks *notificationwebhook.Service
	repo     Repository
	mailer   Mailer
	appURL   string
	log      zerolog.Logger
	now      func() time.Time
}

func NewService(repo Repository, mailer Mailer, appURL string, log zerolog.Logger) *Service {
	return &Service{repo: repo, mailer: mailer, appURL: strings.TrimRight(appURL, "/"), log: log, now: time.Now}
}

// EmailConfigured reports whether alerts will actually be emailed.
func (s *Service) EmailConfigured() bool { return s != nil && s.mailer != nil }

// ListEvents returns a budget's recent events with their delivery logs.
func (s *Service) ListEvents(ctx context.Context, policyID int64) ([]EventView, error) {
	if s == nil || s.repo == nil {
		return []EventView{}, nil
	}
	return s.repo.ListEvents(ctx, policyID, 50)
}

// DispatchOnce delivers the due outbox rows and reports how many it handled.
func (s *Service) DispatchOnce(ctx context.Context) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	now := s.now()
	pending, err := s.repo.ClaimDue(ctx, now, leaseFrom(now), 20)
	if err != nil {
		return 0, err
	}
	for _, p := range pending {
		if err := s.deliver(ctx, p, now); err != nil {
			s.log.Warn().Err(err).Int64("outbox_id", p.OutboxID).Msg("budget alert delivery failed")
		}
	}
	return len(pending), nil
}

func (s *Service) deliver(ctx context.Context, p Pending, now time.Time) error {
	attempts := p.Attempts + 1
	// giveUpOrRetry reschedules the row, or closes it as failed once it has
	// used its attempts, whichever step failed.
	giveUpOrRetry := func(cause error) error {
		if attempts >= MaxAttempts {
			return errors.Join(cause, s.repo.Complete(ctx, p.OutboxID, "failed", now))
		}
		return errors.Join(cause, s.repo.Retry(ctx, p.OutboxID, attempts, now.Add(Backoff(attempts)), cause.Error()))
	}
	// A row late in the batch may have waited out its lease behind the rows
	// before it, and a send can be slow; so the lease is renewed before the
	// recipients are read and before every send. Once another dispatcher holds
	// the row, this one stops: it neither sends nor reschedules.
	hold := func() (bool, error) {
		until := leaseFrom(s.now())
		ok, err := s.repo.Renew(ctx, p.OutboxID, p.LeaseUntil, until)
		if err != nil || !ok {
			return false, err
		}
		p.LeaseUntil = until
		return true, nil
	}
	lost := func() error {
		s.log.Info().Int64("outbox_id", p.OutboxID).Msg("budget alert lease taken over by another dispatcher; leaving the row to it")
		return nil
	}
	if ok, err := hold(); err != nil {
		return err
	} else if !ok {
		return lost()
	}
	recipients, err := s.repo.Recipients(ctx, p)
	if err != nil {
		return giveUpOrRetry(err)
	}
	if len(recipients) == 0 {
		// Nobody to tell — a platform or legacy global budget has no
		// organization, or the organization has no budget managers. Say so in
		// the delivery log rather than closing the row with an empty one.
		if err := s.repo.RecordDeliveries(ctx, p.OutboxID, []Delivery{{
			Channel: ChannelEmail, Recipient: "—", Status: StatusSkipped, At: now,
			Error: "no one to notify: the budget has no organization or the organization has no budget managers",
		}}); err != nil {
			return giveUpOrRetry(err)
		}
		return s.repo.Complete(ctx, p.OutboxID, "delivered", now)
	}
	msg := Render(p, s.appURL)
	failed := 0
	var lastErr error
	for _, r := range recipients {
		d := Delivery{Channel: ChannelEmail, Recipient: r.Email, At: now}
		switch s.mailer {
		case nil:
			d.Status, d.Error = StatusSkipped, "email is not configured on this deployment"
		default:
			if ok, err := hold(); err != nil {
				return err
			} else if !ok {
				return lost()
			}
			msg.To = r.Email
			if err := s.mailer.Send(ctx, msg); err != nil {
				d.Status, d.Error = StatusFailed, err.Error()
				failed++
				lastErr = err
			} else {
				d.Status = StatusSent
			}
		}
		// Each attempt is recorded as soon as it is made, so an address that was
		// reached is known as reached even if a later write fails: the retry
		// that follows skips it rather than emailing it again.
		if err := s.repo.RecordDeliveries(ctx, p.OutboxID, []Delivery{d}); err != nil {
			return giveUpOrRetry(err)
		}
	}
	if failed > 0 {
		if attempts >= MaxAttempts {
			return s.repo.Complete(ctx, p.OutboxID, "failed", now)
		}
		// Some recipients failed: the expected retry path, not a dispatcher
		// failure. The row comes back for the addresses not yet reached.
		s.log.Info().Err(lastErr).Int64("outbox_id", p.OutboxID).Int("failed", failed).Int("attempt", attempts).Msg("budget alert partially delivered; retrying")
		return s.repo.Retry(ctx, p.OutboxID, attempts, now.Add(Backoff(attempts)), lastErr.Error())
	}
	return s.repo.Complete(ctx, p.OutboxID, "delivered", now)
}

// leaseFrom is a lease ending leaseDuration after now, at the microsecond
// precision Postgres stores, so Renew's equality check matches the stored value.
func leaseFrom(now time.Time) time.Time {
	return now.Add(leaseDuration).Truncate(time.Microsecond)
}

// Backoff is 1, 2, 4, 8 … minutes, capped at an hour.
func Backoff(attempts int) time.Duration {
	minutes := math.Min(60, math.Pow(2, float64(attempts-1)))
	return time.Duration(minutes) * time.Minute
}

// Render is the alert email. It is plain text: an alert is read on a phone,
// and nothing in it needs formatting.
func Render(p Pending, appURL string) Message {
	name := budgetName(p)
	subject := fmt.Sprintf("[Tokamak] Budget %q reached %d%%", name, p.Event.Threshold)
	var b strings.Builder
	fmt.Fprintf(&b, "The budget %q", name)
	if p.ScopeName != "" {
		fmt.Fprintf(&b, " (%s)", p.ScopeName)
	}
	if p.OrganizationName != "" {
		fmt.Fprintf(&b, " in %s", p.OrganizationName)
	}
	fmt.Fprintf(&b, " has used %d%% of its limit.\n\n", p.Event.Threshold)
	fmt.Fprintf(&b, "Used: %s of %s\n", amount(p.Event.Dimension, p.Event.Used), amount(p.Event.Dimension, p.Event.Limit))
	fmt.Fprintf(&b, "Period: %s\n", PeriodLabel(p.Policy))
	if strings.HasPrefix(p.Event.SubjectKey, "user:") {
		b.WriteString("This is one member's own allowance.\n")
	}
	when := p.Event.PeriodEnd.In(p.Policy.Location()).Format("Mon 2 Jan 2006 15:04 MST")
	if usagelimits.NormalizedWindowKind(p.Policy.WindowKind) == usagelimits.WindowRolling {
		fmt.Fprintf(&b, "The oldest day's usage is released at %s.\n", when)
	} else if usagelimits.NormalizedWindowKind(p.Policy.WindowKind) == usagelimits.WindowDateRange {
		fmt.Fprintf(&b, "The budget ends at %s.\n", when)
	} else {
		fmt.Fprintf(&b, "It resets at %s.\n", when)
	}
	if p.Policy.EnforcementMode == usagelimits.EnforcementBlock {
		if p.Event.Threshold >= 100 {
			b.WriteString("\nRequests this budget covers are now refused until it resets.\n")
		} else {
			b.WriteString("\nAt 100% requests this budget covers are refused until it resets.\n")
		}
	} else {
		b.WriteString("\nThis budget only tracks usage; requests are not refused.\n")
	}
	if appURL != "" {
		fmt.Fprintf(&b, "\nReview it: %s/admin/organization/limits?policy=%d\n", appURL, p.Policy.ID)
	}
	b.WriteString("\nYou receive this because you manage this organization's budgets or are subject to this budget.\n")
	return Message{Subject: subject, Body: b.String()}
}

func budgetName(p Pending) string {
	if p.Policy.Name != nil && strings.TrimSpace(*p.Policy.Name) != "" {
		return strings.TrimSpace(*p.Policy.Name)
	}
	return "Budget #" + strconv.FormatInt(p.Policy.ID, 10)
}

func amount(dimension usagelimits.LimitDimension, v decimal.Decimal) string {
	switch dimension {
	case usagelimits.DimensionUSD:
		return "$" + v.StringFixed(2)
	case usagelimits.DimensionRequests:
		return v.StringFixed(0) + " requests"
	default:
		return v.StringFixed(0) + " tokens"
	}
}

// PeriodLabel describes a budget's period in words.
func PeriodLabel(p usagelimits.Policy) string {
	zone := ""
	if name := p.Location().String(); name != "UTC" {
		zone = " (" + name + ")"
	} else if usagelimits.IsZoned(usagelimits.NormalizedWindowKind(p.WindowKind)) {
		zone = " (UTC)"
	}
	switch usagelimits.NormalizedWindowKind(p.WindowKind) {
	case usagelimits.WindowRolling:
		days := 0
		if p.RollingDays != nil {
			days = *p.RollingDays
		}
		return fmt.Sprintf("rolling %d days%s", days, zone)
	case usagelimits.WindowCalendarWeek:
		return "calendar week" + zone
	case usagelimits.WindowCalendarMonth:
		return "calendar month" + zone
	case usagelimits.WindowCalendarQuarter:
		return "calendar quarter" + zone
	case usagelimits.WindowCalendarYear:
		return "calendar year" + zone
	case usagelimits.WindowDateRange:
		if p.StartsAt != nil && p.EndsAt != nil {
			return fmt.Sprintf("%s to %s", p.StartsAt.UTC().Format("2 Jan 2006"), p.EndsAt.UTC().Format("2 Jan 2006"))
		}
		return "date range"
	default:
		return (time.Duration(p.WindowSeconds) * time.Second).String() + " from the first request"
	}
}
