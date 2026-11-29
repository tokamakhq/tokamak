// Package usagereportrepo persists monthly usage reports and reads the month
// of usage they are built from (domain/usagereport).
package usagereportrepo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagereport"
	"tokamak/core/internal/infra/database/transaction"
)

// Repository implements usagereport.Store and usagereport.DataReader.
type Repository struct {
	db *transaction.Database
}

var (
	_ usagereport.Store      = (*Repository)(nil)
	_ usagereport.DataReader = (*Repository)(nil)
)

// NewRepository wires the repository.
func NewRepository(db *transaction.Database) *Repository { return &Repository{db: db} }

func (r *Repository) conn(ctx context.Context) *gorm.DB { return r.db.GetTx(ctx).WithContext(ctx) }

// reportRow is one org_usage_reports row.
type reportRow struct {
	ID               string
	OrganizationID   uint
	PeriodMonth      time.Time
	State            string
	Partial          bool
	Trigger          string
	SchemaVersion    int
	Snapshot         []byte
	Error            *string
	CreatedBy        *uint
	CreatedAt        time.Time
	StartedAt        *time.Time
	FinishedAt       *time.Time
	LeaseUntil       *time.Time
	GenerateAttempts int
	NotifiedAt       *time.Time
	NotifyAttempts   int
	NotifyError      *string
}

func (row reportRow) toDomain() usagereport.Report {
	return usagereport.Report{
		ID: row.ID, OrganizationID: row.OrganizationID, Month: usagereport.MonthOf(row.PeriodMonth),
		State: usagereport.State(row.State), Partial: row.Partial, Trigger: usagereport.Trigger(row.Trigger),
		SchemaVersion: row.SchemaVersion, Snapshot: row.Snapshot, Error: deref(row.Error), CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt, LeaseUntil: row.LeaseUntil,
		GenerateAttempts: row.GenerateAttempts, NotifiedAt: row.NotifiedAt, NotifyAttempts: row.NotifyAttempts, NotifyError: deref(row.NotifyError),
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

const listColumns = `id, organization_id, period_month, state, partial, trigger, schema_version, error, created_by,
	created_at, started_at, finished_at, lease_until, generate_attempts, notified_at, notify_attempts, notify_error`

// listColumnsOf is listColumns qualified by a table alias, for statements
// (UPDATE ... FROM) where a bare column name would be ambiguous.
func listColumnsOf(alias string) string {
	cols := strings.Split(listColumns, ",")
	for i, c := range cols {
		cols[i] = alias + "." + strings.TrimSpace(c)
	}
	return strings.Join(cols, ", ")
}

// scheduledIndex admits one scheduled report per organization and month, in
// any state, so overlapping schedulers queue a month once.
const scheduledIndex = "org_usage_reports_one_scheduled"

// Create inserts a queued report. The partial unique index admits one queued
// or running full-month report per organization and month; a scheduled
// report also takes its month's schedule_month slot, which admits one
// scheduled report per organization and month whatever its state. Either
// clash is ErrExists; a reused id is not.
func (r *Repository) Create(ctx context.Context, rep usagereport.Report) error {
	var scheduleMonth *time.Time
	if rep.Trigger == usagereport.TriggerSchedule {
		m := rep.Month.Start()
		scheduleMonth = &m
	}
	res := r.conn(ctx).Exec(`
		INSERT INTO org_usage_reports (id, organization_id, period_month, state, partial, trigger, schema_version, created_by, created_at,
			schedule_month)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (organization_id, period_month) WHERE NOT partial AND state IN ('queued', 'running') DO NOTHING`,
		rep.ID, rep.OrganizationID, rep.Month.Start(), string(rep.State), rep.Partial, string(rep.Trigger), rep.SchemaVersion,
		rep.CreatedBy, rep.CreatedAt, scheduleMonth)
	if res.Error != nil {
		if uniqueViolationOn(res.Error, scheduledIndex) {
			return usagereport.ErrExists
		}
		return res.Error
	}
	if res.RowsAffected == 0 {
		return usagereport.ErrExists
	}
	return nil
}

func uniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505" && pgErr.ConstraintName == constraint
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "23505" && pqErr.Constraint == constraint
	}
	return false
}

// maxErrorBytes bounds a stored error or notify_error.
const maxErrorBytes = 2000

// boundedText makes msg storable in a text column: invalid UTF-8 and NUL
// bytes (both refused by PostgreSQL, SQLSTATE 22021) are replaced, and the
// result is cut to at most max bytes on a rune boundary.
func boundedText(msg string, max int) string {
	msg = strings.ToValidUTF8(msg, "\uFFFD")
	msg = strings.ReplaceAll(msg, "\x00", "\uFFFD")
	if len(msg) <= max {
		return msg
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut]
}

func (r *Repository) LatestComplete(ctx context.Context, orgID uint, m usagereport.Month) (*usagereport.Report, error) {
	var rows []reportRow
	if err := r.conn(ctx).Raw(`SELECT `+listColumns+` FROM org_usage_reports
		WHERE organization_id = ? AND period_month = ? AND NOT partial AND state IN ('queued', 'running', 'done')
		ORDER BY created_at DESC LIMIT 1`, orgID, m.Start()).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rep := rows[0].toDomain()
	return &rep, nil
}

func (r *Repository) List(ctx context.Context, orgID uint, limit int) ([]usagereport.Report, error) {
	var rows []reportRow
	if err := r.conn(ctx).Raw(`SELECT `+listColumns+` FROM org_usage_reports
		WHERE organization_id = ? ORDER BY period_month DESC, created_at DESC LIMIT ?`, orgID, limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]usagereport.Report, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toDomain())
	}
	return out, nil
}

func (r *Repository) Get(ctx context.Context, orgID uint, id string) (*usagereport.Report, error) {
	var rows []reportRow
	if err := r.conn(ctx).Raw(`SELECT `+listColumns+`, snapshot FROM org_usage_reports
		WHERE organization_id = ? AND id = ?`, orgID, id).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, usagereport.ErrNotFound
	}
	rep := rows[0].toDomain()
	return &rep, nil
}

// AbandonedError is the stored error of a report whose every build attempt
// ended without a result (the worker stopped, or its lease ran out first).
func AbandonedError(attempts int) string {
	return fmt.Sprintf("report generation abandoned after %d attempts: no attempt recorded a result before its lease expired", attempts)
}

// Claim leases the oldest queued report, or one whose worker's lease ran out,
// and counts the attempt in the same statement. A row that already used
// maxAttempts is failed here instead of leased: the lease is cleared (no late
// Finish or Fail of an earlier holder matches it any more), finished_at is
// now, and the one-per-month slot of the schema frees as with any failure; a
// scheduled report keeps its the schema slot, so the month is not rescheduled.
func (r *Repository) Claim(ctx context.Context, now, leaseUntil time.Time, maxAttempts int) (*usagereport.Report, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var rows []reportRow
	// exhausted is the row as it was before this claim: its attempts are used up.
	err := r.conn(ctx).Raw(`
		UPDATE org_usage_reports r SET
			state = CASE WHEN due.exhausted THEN 'failed' ELSE 'running' END,
			generate_attempts = CASE WHEN due.exhausted THEN r.generate_attempts ELSE r.generate_attempts + 1 END,
			started_at = COALESCE(r.started_at, ?::timestamptz),
			lease_until = CASE WHEN due.exhausted THEN NULL ELSE ?::timestamptz END,
			finished_at = CASE WHEN due.exhausted THEN ?::timestamptz ELSE r.finished_at END,
			error = CASE WHEN due.exhausted THEN ?::text ELSE r.error END
		  FROM (SELECT id, generate_attempts >= ?::integer AS exhausted FROM org_usage_reports
			 WHERE state = 'queued' OR (state = 'running' AND lease_until < ?::timestamptz)
			 ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED) due
		 WHERE r.id = due.id
		RETURNING `+listColumnsOf("r"), now, leaseUntil, now, AbandonedError(maxAttempts), maxAttempts, now).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rep := rows[0].toDomain()
	return &rep, nil
}

func (r *Repository) Finish(ctx context.Context, id string, held time.Time, snapshot []byte, partial bool, at time.Time) (bool, error) {
	res := r.conn(ctx).Exec(`
		UPDATE org_usage_reports SET state = 'done', snapshot = ?::jsonb, partial = ?, finished_at = ?, lease_until = NULL, error = NULL
		 WHERE id = ? AND state = 'running' AND lease_until = ?`, string(snapshot), partial, at, id, held)
	return res.RowsAffected == 1, res.Error
}

func (r *Repository) Fail(ctx context.Context, id string, held time.Time, msg string, at time.Time) error {
	msg = boundedText(msg, maxErrorBytes)
	return r.conn(ctx).Exec(`
		UPDATE org_usage_reports SET state = 'failed', error = ?, finished_at = ?, lease_until = NULL
		 WHERE id = ? AND state = 'running' AND lease_until = ?`, msg, at, id, held).Error
}

type settingsRow struct {
	OrganizationID uint
	MonthlyAuto    bool
	EmailAdmins    bool
	UpdatedBy      *uint
	UpdatedAt      time.Time
}

func (r *Repository) Settings(ctx context.Context, orgID uint) (usagereport.Settings, error) {
	var rows []settingsRow
	if err := r.conn(ctx).Raw(`SELECT organization_id, monthly_auto, email_admins, updated_by, updated_at
		FROM org_usage_report_settings WHERE organization_id = ?`, orgID).Scan(&rows).Error; err != nil {
		return usagereport.Settings{}, err
	}
	if len(rows) == 0 {
		return usagereport.DefaultSettings(orgID), nil
	}
	row := rows[0]
	return usagereport.Settings{OrganizationID: row.OrganizationID, MonthlyAuto: row.MonthlyAuto, EmailAdmins: row.EmailAdmins,
		UpdatedBy: row.UpdatedBy, UpdatedAt: row.UpdatedAt}, nil
}

func (r *Repository) SaveSettings(ctx context.Context, s usagereport.Settings) error {
	return r.conn(ctx).Exec(`
		INSERT INTO org_usage_report_settings (organization_id, monthly_auto, email_admins, updated_by, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (organization_id) DO UPDATE SET monthly_auto = EXCLUDED.monthly_auto, email_admins = EXCLUDED.email_admins,
			updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`,
		s.OrganizationID, s.MonthlyAuto, s.EmailAdmins, s.UpdatedBy, s.UpdatedAt).Error
}

func (r *Repository) ScheduleCandidates(ctx context.Context, m usagereport.Month, limit int) ([]uint, error) {
	var ids []uint
	err := r.conn(ctx).Raw(`
		SELECT o.id FROM organizations o
		  LEFT JOIN org_usage_report_settings s ON s.organization_id = o.id
		 WHERE o.archived_at IS NULL
		   AND o.enabled_features->>?::text = 'true'
		   AND COALESCE(s.monthly_auto, true)
		   AND o.created_at < ?
		   AND NOT EXISTS (SELECT 1 FROM org_usage_reports r
		                    WHERE r.organization_id = o.id AND r.period_month = ? AND r.trigger = 'schedule')
		 ORDER BY o.id LIMIT ?`, usagereport.FeatureKey, m.End(), m.Start(), limit).Scan(&ids).Error
	return ids, err
}

func (r *Repository) PendingNotifications(ctx context.Context, since time.Time, maxAttempts, limit int) ([]usagereport.Report, error) {
	var rows []reportRow
	err := r.conn(ctx).Raw(`SELECT `+listColumns+` FROM org_usage_reports r
		 WHERE r.trigger = 'schedule' AND r.state = 'done' AND r.notified_at IS NULL
		   AND r.notify_attempts < ? AND r.finished_at >= ?
		   AND EXISTS (SELECT 1 FROM org_usage_report_settings s WHERE s.organization_id = r.organization_id AND s.email_admins)
		 ORDER BY r.finished_at LIMIT ?`, maxAttempts, since, limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]usagereport.Report, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toDomain())
	}
	return out, nil
}

// ClaimNotification leases one announcement attempt. The UPDATE re-checks
// every PendingNotifications condition on the row it locks, so of two
// replicas that read the same pending list only one claims each attempt; a
// live lease (notify_lease_until at or after now) is refused.
func (r *Repository) ClaimNotification(ctx context.Context, id string, since, now, leaseUntil time.Time, maxAttempts int) (*usagereport.NotificationClaim, error) {
	// The delivery set comes back as JSON text: gorm cannot scan a bare
	// text[] into a struct field.
	var rows []struct {
		NotifyAttempts  int
		NotifyDelivered string
	}
	err := r.conn(ctx).Raw(`
		UPDATE org_usage_reports r SET notify_attempts = r.notify_attempts + 1, notify_lease_until = ?
		 WHERE r.id = ? AND r.trigger = 'schedule' AND r.state = 'done' AND r.notified_at IS NULL
		   AND r.notify_attempts < ? AND r.finished_at >= ?
		   AND (r.notify_lease_until IS NULL OR r.notify_lease_until < ?)
		   AND EXISTS (SELECT 1 FROM org_usage_report_settings s WHERE s.organization_id = r.organization_id AND s.email_admins)
		RETURNING r.notify_attempts, to_json(r.notify_delivered)::text AS notify_delivered`, leaseUntil, id, maxAttempts, since, now).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var delivered []string
	if err := json.Unmarshal([]byte(rows[0].NotifyDelivered), &delivered); err != nil {
		return nil, fmt.Errorf("decode usage report delivery set: %w", err)
	}
	return &usagereport.NotificationClaim{Attempt: rows[0].NotifyAttempts, Delivered: delivered}, nil
}

// MarkNotified records a claimed attempt's outcome and releases the lease,
// fenced on the lease the worker holds. Delivery keys merge into the stored
// set.
func (r *Repository) MarkNotified(ctx context.Context, id string, held time.Time, at *time.Time, errMsg string, delivered []string) (bool, error) {
	var errCol *string
	if errMsg != "" {
		errMsg = boundedText(errMsg, maxErrorBytes)
		errCol = &errMsg
	}
	keys := pq.StringArray(append([]string{}, delivered...))
	res := r.conn(ctx).Exec(`
		UPDATE org_usage_reports SET notified_at = ?, notify_error = ?, notify_lease_until = NULL,
			notify_delivered = ARRAY(SELECT DISTINCT d FROM unnest(notify_delivered || ?::text[]) AS d ORDER BY d)
		 WHERE id = ? AND notified_at IS NULL AND notify_lease_until = ?`,
		at, errCol, keys, id, held)
	return res.RowsAffected == 1, res.Error
}

// recipientRoles are the roles holding org.admin in the fixed role catalog.
var recipientRoles = []string{"owner", "admin"}

func (r *Repository) Recipients(ctx context.Context, orgID uint) ([]string, error) {
	var emails []string
	err := r.conn(ctx).Raw(`
		SELECT DISTINCT lower(u.email) FROM organization_members m JOIN users u ON u.id = m.user_id
		 WHERE m.organization_id = ? AND m.role IN ? AND u.deleted_at IS NULL AND COALESCE(u.email, '') <> ''
		 ORDER BY 1`, orgID, recipientRoles).Scan(&emails).Error
	return emails, err
}
