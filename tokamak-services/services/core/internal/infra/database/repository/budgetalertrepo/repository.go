// Package budgetalertrepo is the Postgres side of budget alert delivery:
// the notification outbox, its delivery log and recipient resolution.
package budgetalertrepo

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/usagelimitsrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// maxMemberRecipients caps how many members of a shared team budget are
// emailed; the organization's budget managers are always included.
const maxMemberRecipients = 50

// managerRoles hold org.usage_limits.manage in the fixed role catalog.
var managerRoles = []string{"owner", "admin", "billing_admin"}

type Repository struct {
	db *transaction.Database
}

var _ budgetalerts.Repository = (*Repository)(nil)

func NewRepository(db *transaction.Database) *Repository {
	return &Repository{db: db}
}

func (r *Repository) conn(ctx context.Context) *gorm.DB { return r.db.GetTx(ctx).WithContext(ctx) }

type claimedRow struct {
	ID            int64
	Attempts      int
	BudgetEventID int64
}

func (r *Repository) ClaimDue(ctx context.Context, now, leaseUntil time.Time, limit int) ([]budgetalerts.Pending, error) {
	var rows []claimedRow
	// Leasing by moving next_attempt_at forward makes the claim one statement:
	// a second dispatcher's SKIP LOCKED scan cannot see a row this one took,
	// and a dispatcher that dies mid-delivery releases it when the lease ends.
	err := r.conn(ctx).Raw(`
		UPDATE notification_outbox o SET next_attempt_at = ?
		 WHERE o.id IN (
			SELECT id FROM notification_outbox
			 WHERE status = 'pending' AND kind = ? AND next_attempt_at <= ?
			 ORDER BY next_attempt_at, id
			 LIMIT ? FOR UPDATE SKIP LOCKED)
		RETURNING o.id, o.attempts, o.budget_event_id`,
		leaseUntil, usagelimitsrepo.NotificationKindBudgetThreshold, now, limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]budgetalerts.Pending, 0, len(rows))
	for _, row := range rows {
		p, err := r.load(ctx, row)
		p.LeaseUntil = leaseUntil
		if err != nil {
			// One row that cannot be loaded must not strand the rest of the
			// leased batch: it is rescheduled (or closed once out of attempts)
			// on its own, and the others are delivered. Both the load error and
			// any failure to reschedule are logged, since otherwise the row
			// would sit leased with nothing recording why.
			attempts := row.Attempts + 1
			var resched error
			if attempts >= budgetalerts.MaxAttempts {
				resched = r.Complete(ctx, row.ID, "failed", now)
			} else {
				resched = r.Retry(ctx, row.ID, attempts, now.Add(budgetalerts.Backoff(attempts)), err.Error())
			}
			log.Warn().Err(err).AnErr("reschedule_error", resched).Int64("outbox_id", row.ID).Int("attempt", attempts).Msg("[budget-alerts] outbox row could not be loaded")
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (r *Repository) load(ctx context.Context, row claimedRow) (budgetalerts.Pending, error) {
	p := budgetalerts.Pending{OutboxID: row.ID, Attempts: row.Attempts}
	if err := r.conn(ctx).First(&p.Event, row.BudgetEventID).Error; err != nil {
		return p, err
	}
	if err := r.conn(ctx).First(&p.Policy, p.Event.PolicyID).Error; err != nil {
		return p, err
	}
	if p.Event.OrganizationID != nil {
		var names []string
		if err := r.conn(ctx).Table("organizations").Where("id = ?", *p.Event.OrganizationID).Pluck("name", &names).Error; err != nil {
			return p, err
		}
		if len(names) == 1 {
			p.OrganizationName = names[0]
		}
	}
	name, err := r.scopeName(ctx, p.Policy)
	if err != nil {
		return p, err
	}
	p.ScopeName = name
	return p, nil
}

func (r *Repository) scopeName(ctx context.Context, policy usagelimits.Policy) (string, error) {
	if policy.ScopeID == nil {
		return "", nil
	}
	var names []string
	var err error
	switch policy.ScopeKind {
	case usagelimits.ScopeTeam:
		err = r.conn(ctx).Table("teams").Where("id = ?", *policy.ScopeID).Pluck("name", &names).Error
		if len(names) == 1 {
			names[0] = "team " + names[0]
		}
	case usagelimits.ScopeUser:
		err = r.conn(ctx).Table("users").Where("id = ?", *policy.ScopeID).Pluck("email", &names).Error
	default:
		return "", nil
	}
	if err != nil || len(names) != 1 {
		return "", err
	}
	return names[0], nil
}

func (r *Repository) Recipients(ctx context.Context, p budgetalerts.Pending) ([]budgetalerts.Recipient, error) {
	var out []budgetalerts.Recipient
	seen := map[string]bool{}
	add := func(emails []string, reason string) {
		for _, e := range emails {
			e = strings.ToLower(strings.TrimSpace(e))
			if e == "" || seen[e] {
				continue
			}
			seen[e] = true
			out = append(out, budgetalerts.Recipient{Email: e, Reason: reason})
		}
	}
	if p.Event.OrganizationID == nil {
		return nil, nil
	}
	org := *p.Event.OrganizationID
	var managers []string
	if err := r.conn(ctx).Table("organization_members m").Joins("JOIN users u ON u.id = m.user_id").
		Where("m.organization_id = ? AND m.role IN ?", org, managerRoles).Order("u.id").Pluck("u.email", &managers).Error; err != nil {
		return nil, err
	}
	add(managers, "manager")

	// Members hear about the budget they are subject to: their own allowance,
	// or a team pool they draw on. An organization-wide shared pool is only
	// announced to its managers, not to the whole organization.
	var members []string
	switch {
	case strings.HasPrefix(p.Event.SubjectKey, "user:"):
		id, err := strconv.ParseUint(strings.TrimPrefix(p.Event.SubjectKey, "user:"), 10, 64)
		if err == nil {
			if err := r.conn(ctx).Table("users").Where("id = ?", id).Pluck("email", &members).Error; err != nil {
				return nil, err
			}
		}
	case p.Policy.ScopeKind == usagelimits.ScopeTeam && p.Policy.ScopeID != nil:
		if err := r.conn(ctx).Table("team_members tm").Joins("JOIN users u ON u.id = tm.user_id").
			Where("tm.team_id = ?", *p.Policy.ScopeID).Order("u.id").Limit(maxMemberRecipients).Pluck("u.email", &members).Error; err != nil {
			return nil, err
		}
	}
	add(members, "member")

	// A retry only reaches the addresses the earlier attempts did not.
	var reached []string
	if err := r.conn(ctx).Table("notification_deliveries").Where("outbox_id = ? AND status = ?", p.OutboxID, budgetalerts.StatusSent).
		Pluck("recipient", &reached).Error; err != nil {
		return nil, err
	}
	done := map[string]bool{}
	for _, e := range reached {
		done[e] = true
	}
	remaining := out[:0]
	for _, rcpt := range out {
		if !done[rcpt.Email] {
			remaining = append(remaining, rcpt)
		}
	}
	return remaining, nil
}

func (r *Repository) RecordDeliveries(ctx context.Context, outboxID int64, deliveries []budgetalerts.Delivery) error {
	for _, d := range deliveries {
		if err := r.conn(ctx).Exec(`INSERT INTO notification_deliveries (outbox_id, channel, recipient, status, error, attempted_at) VALUES (?, ?, ?, ?, NULLIF(?, ''), ?)`,
			outboxID, d.Channel, d.Recipient, d.Status, truncate(d.Error, 1000), d.At).Error; err != nil {
			return err
		}
	}
	return nil
}

// Renew moves the lease forward only while it is still the one held: the
// next_attempt_at this dispatcher set. A row that lapsed and was claimed again
// carries the other dispatcher's lease, so the update matches nothing.
func (r *Repository) Renew(ctx context.Context, outboxID int64, held, until time.Time) (bool, error) {
	res := r.conn(ctx).Exec(`UPDATE notification_outbox SET next_attempt_at = ? WHERE id = ? AND status = 'pending' AND next_attempt_at = ?`,
		until, outboxID, held)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

func (r *Repository) Complete(ctx context.Context, outboxID int64, status string, now time.Time) error {
	return r.conn(ctx).Exec(`UPDATE notification_outbox SET status = ?, completed_at = ?, attempts = attempts + 1 WHERE id = ?`, status, now, outboxID).Error
}

func (r *Repository) Retry(ctx context.Context, outboxID int64, attempts int, next time.Time, lastErr string) error {
	return r.conn(ctx).Exec(`UPDATE notification_outbox SET attempts = ?, next_attempt_at = ?, last_error = ? WHERE id = ?`, attempts, next, truncate(lastErr, 1000), outboxID).Error
}

type deliveryRow struct {
	EventID     int64
	Channel     string
	Recipient   string
	Status      string
	Error       *string
	AttemptedAt time.Time
}

func (r *Repository) ListEvents(ctx context.Context, policyID int64, limit int) ([]budgetalerts.EventView, error) {
	var events []usagelimits.Event
	if err := r.conn(ctx).Where("policy_id = ?", policyID).Order("occurred_at DESC, id DESC").Limit(limit).Find(&events).Error; err != nil {
		return nil, err
	}
	out := make([]budgetalerts.EventView, 0, len(events))
	if len(events) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(events))
	for _, e := range events {
		ids = append(ids, e.ID)
	}
	var rows []deliveryRow
	if err := r.conn(ctx).Raw(`SELECT o.budget_event_id AS event_id, d.channel, d.recipient, d.status, d.error, d.attempted_at
		FROM notification_deliveries d JOIN notification_outbox o ON o.id = d.outbox_id
		WHERE o.budget_event_id IN ? ORDER BY d.attempted_at, d.id`, ids).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load budget alert deliveries: %w", err)
	}
	byEvent := map[int64][]budgetalerts.Delivery{}
	for _, row := range rows {
		d := budgetalerts.Delivery{Channel: row.Channel, Recipient: row.Recipient, Status: row.Status, At: row.AttemptedAt}
		if row.Error != nil {
			d.Error = *row.Error
		}
		byEvent[row.EventID] = append(byEvent[row.EventID], d)
	}
	for _, e := range events {
		deliveries := byEvent[e.ID]
		if deliveries == nil {
			deliveries = []budgetalerts.Delivery{}
		}
		out = append(out, budgetalerts.EventView{Event: e, Deliveries: deliveries})
	}
	return out, nil
}

// truncate cuts s to at most n bytes on a rune boundary, so the text stays
// valid UTF-8 for Postgres.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
