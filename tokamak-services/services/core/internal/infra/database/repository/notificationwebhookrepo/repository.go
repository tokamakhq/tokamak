package notificationwebhookrepo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/notificationwebhook"
)

type Repository struct{ db *gorm.DB }

func (repo *Repository) ListForRekey(ctx context.Context, currentKeyID string) ([]notificationwebhook.Settings, error) {
	var rows []notificationwebhook.Settings
	err := repo.db.WithContext(ctx).Raw(`SELECT organization_id, revision::text, secret_ciphertext AS ciphertext, secret_key_id AS key_id
 FROM notification_webhooks WHERE secret_key_id <> ? ORDER BY organization_id LIMIT 200`, currentKeyID).Scan(&rows).Error
	return rows, failure(ctx, err)
}

func (repo *Repository) Rekey(ctx context.Context, previous notificationwebhook.Settings, ciphertext, keyID string) error {
	return failure(ctx, repo.db.WithContext(ctx).Exec(`UPDATE notification_webhooks SET secret_ciphertext=?, secret_key_id=?
 WHERE organization_id=? AND revision=?::uuid AND secret_ciphertext=? AND secret_key_id=?`, ciphertext, keyID,
		previous.OrganizationID, previous.Revision, previous.Ciphertext, previous.KeyID).Error)
}

func New(db *gorm.DB) *Repository { return &Repository{db: db} }

func failure(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "webhook persistence failed", "a91d0848-e745-4274-99f4-e718117c46e0")
}

func (repo *Repository) Get(ctx context.Context, orgID uint) (notificationwebhook.Settings, error) {
	settings := notificationwebhook.Settings{OrganizationID: orgID}
	result := repo.db.WithContext(ctx).Raw(`SELECT organization_id, url, enabled, revision::text, true AS configured FROM notification_webhooks WHERE organization_id = ?`, orgID).Scan(&settings)
	return settings, failure(ctx, result.Error)
}

func (repo *Repository) Save(ctx context.Context, settings notificationwebhook.Settings) error {
	return failure(ctx, repo.db.WithContext(ctx).Exec(`INSERT INTO notification_webhooks
 (organization_id, url, enabled, revision, secret_ciphertext, secret_key_id)
 VALUES (?, ?, ?, ?::uuid, ?, ?)
 ON CONFLICT (organization_id) DO UPDATE SET url = EXCLUDED.url, enabled = EXCLUDED.enabled,
 revision = EXCLUDED.revision, secret_ciphertext = EXCLUDED.secret_ciphertext,
 secret_key_id = EXCLUDED.secret_key_id, updated_at = now()`,
		settings.OrganizationID, settings.URL, settings.Enabled, settings.Revision, settings.Ciphertext, settings.KeyID).Error)
}

func (repo *Repository) Claim(ctx context.Context, now time.Time) ([]notificationwebhook.Job, error) {
	lease := now.Add(5 * time.Minute).Truncate(time.Microsecond)
	var rows []struct {
		ID              int64
		Attempts        int
		OrganizationID  uint
		Revision        string
		CurrentRevision string
		URL             string
		Enabled         bool
		Ciphertext      string
		KeyID           string
		Payload         string
	}
	err := repo.db.WithContext(ctx).Raw(`WITH claimed AS (
 UPDATE notification_outbox SET next_attempt_at = ? WHERE id IN (
 SELECT id FROM notification_outbox WHERE kind = 'budget.threshold.webhook'
 AND status = 'pending' AND next_attempt_at <= ? ORDER BY next_attempt_at, id LIMIT 10 FOR UPDATE SKIP LOCKED)
 RETURNING *)
 SELECT job.id, job.attempts, job.organization_id, job.payload->>'revision' AS revision,
 COALESCE(endpoint.revision::text, '') AS current_revision, COALESCE(endpoint.url, '') AS url,
 COALESCE(endpoint.enabled, false) AS enabled, COALESCE(endpoint.secret_ciphertext, '') AS ciphertext,
 COALESCE(endpoint.secret_key_id, '') AS key_id,
 jsonb_build_object('type', 'budget.threshold', 'event_id', event.id::text,
 'organization_id', job.organization_id::text, 'policy_id', event.policy_id::text,
 'threshold', event.threshold, 'dimension', event.dimension, 'used', event.used::text,
 'limit', event.limit_value::text, 'occurred_at', event.occurred_at,
 'period_start', event.period_start, 'period_end', event.period_end)::text AS payload
 FROM claimed job JOIN budget_events event ON event.id = job.budget_event_id
 LEFT JOIN notification_webhooks endpoint ON endpoint.organization_id = job.organization_id`, lease, now).Scan(&rows).Error
	if err != nil {
		return nil, failure(ctx, err)
	}
	jobs := make([]notificationwebhook.Job, 0, len(rows))
	for _, row := range rows {
		jobs = append(jobs, notificationwebhook.Job{ID: row.ID, Attempts: row.Attempts, Lease: lease,
			Revision: row.Revision, Payload: json.RawMessage(row.Payload),
			Settings: notificationwebhook.Settings{OrganizationID: row.OrganizationID, Revision: row.CurrentRevision,
				URL: row.URL, Enabled: row.Enabled, Ciphertext: row.Ciphertext, KeyID: row.KeyID}})
	}
	return jobs, nil
}

func (repo *Repository) Finish(ctx context.Context, job notificationwebhook.Job, status, detail string, now time.Time) error {
	state := "delivered"
	if status == "failed" {
		state = "pending"
		if job.Attempts+1 >= 6 {
			state = "failed"
		}
	}
	next := now.Add(time.Minute * time.Duration(1<<min(job.Attempts, 5)))
	return failure(ctx, repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Exec(`UPDATE notification_outbox SET status = ?, attempts = attempts + 1,
 next_attempt_at = ?, last_error = NULLIF(?, ''), completed_at = CASE WHEN ? = 'pending' THEN NULL ELSE ?::timestamptz END
 WHERE id = ? AND kind = 'budget.threshold.webhook' AND status = 'pending'
 AND next_attempt_at = ? AND next_attempt_at > ?`, state, next, detail, state, now, job.ID, job.Lease, now)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		return tx.Exec(`INSERT INTO notification_deliveries(outbox_id, channel, recipient, status, error, attempted_at)
 VALUES (?, 'webhook', ?, ?, NULLIF(?, ''), ?)`, job.ID, "endpoint:"+job.Revision, status, detail, now).Error
	}))
}
