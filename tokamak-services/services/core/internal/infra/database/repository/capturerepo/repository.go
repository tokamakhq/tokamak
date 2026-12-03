// Package capturerepo is the Postgres store behind domain/capture: settings,
// destinations, the staging outbox, the search index and the block index.
// It runs on the capture pool (ProvideCaptureDB), never on settlement's.
package capturerepo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/capture"
)

// Repository implements capture.Repository.
type Repository struct{ db *gorm.DB }

// New builds the repository on the capture pool.
func New(db *gorm.DB) *Repository { return &Repository{db: db} }

var _ capture.Repository = (*Repository)(nil)

type settingsRow struct {
	OrganizationID      uint
	Mode                string
	Images              string
	RawSSE              bool `gorm:"column:raw_sse"`
	RetentionDays       int
	MemberOptOutAllowed bool
	MemberSelfExport    bool
	RequireTag          bool
	Redact              bool
	DefaultTags         pq.StringArray `gorm:"type:text[]"`
	DroppedCount        int64
	UpdatedBy           *uint
	UpdatedAt           time.Time
}

func (r settingsRow) domain() capture.Settings {
	tags := []string(r.DefaultTags)
	if tags == nil {
		tags = []string{}
	}
	return capture.Settings{OrganizationID: r.OrganizationID, Mode: capture.Mode(r.Mode), Images: capture.Images(r.Images),
		RawSSE: r.RawSSE, RetentionDays: r.RetentionDays, MemberOptOutAllowed: r.MemberOptOutAllowed, MemberSelfExport: r.MemberSelfExport, RequireTag: r.RequireTag,
		Redact: r.Redact, DefaultTags: tags, DroppedCount: r.DroppedCount, UpdatedBy: r.UpdatedBy, UpdatedAt: r.UpdatedAt}
}

// RecordOwnerSQL is the statement an operator runs (in core's schema) to
// record backend as the owner after moving the platform objects. It is an
// upsert keyed by the singleton id: an upgraded database whose S3 owner was
// only inferred from existing platform rows has no row yet, and an UPDATE
// would change nothing there. The mismatch log prints exactly this text,
// and the Postgres tests run it.
func RecordOwnerSQL(backend string) string {
	return "INSERT INTO capture_platform_backend (id, backend) VALUES (1, '" + backend + "') " +
		"ON CONFLICT (id) DO UPDATE SET backend = EXCLUDED.backend, recorded_at = now();"
}

// PlatformBackend is the owner of the platform capture objects as a claim
// would settle it, without recording anything: the recorded owner; else
// "s3" when platform object references already exist (an upgrade, see
// ClaimPlatformBackend); else "" (a fresh install, nothing owned yet).
func (r *Repository) PlatformBackend(ctx context.Context) (string, error) {
	var owners []string
	if err := r.db.WithContext(ctx).Raw(`SELECT COALESCE(
		(SELECT backend FROM capture_platform_backend WHERE id = 1),
		CASE WHEN EXISTS (SELECT 1 FROM capture_records WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_exports WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_sessions WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_blocks WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_outbox WHERE destination = @p)
		THEN @s3 END, '')`,
		map[string]any{"p": capture.DestinationPlatform, "s3": "s3"}).Scan(&owners).Error; err != nil {
		return "", err
	}
	if len(owners) == 0 {
		return "", nil
	}
	return owners[0], nil
}

// ClaimPlatformBackend makes sure capture_platform_backend names an owner of
// the platform capture objects and returns it. When no owner is recorded it
// records one in a single statement: "s3" when any platform object
// reference already exists (an upgrade: before Tokamak Lite the platform
// store was S3 only, whatever its bucket is called), else configured (a
// fresh install). The INSERT's source is guarded by WHERE NOT EXISTS on the
// owner row, so once an owner is recorded no legacy scan runs on later
// starts; ON CONFLICT DO NOTHING plus the read-back still settle concurrent
// first starts on one owner.
func (r *Repository) ClaimPlatformBackend(ctx context.Context, configured string) (string, error) {
	if err := r.db.WithContext(ctx).Exec(`INSERT INTO capture_platform_backend (id, backend)
		SELECT 1, CASE WHEN EXISTS (SELECT 1 FROM capture_records WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_exports WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_sessions WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_blocks WHERE storage_provider = @p)
			OR EXISTS (SELECT 1 FROM capture_outbox WHERE destination = @p)
		THEN @s3 ELSE @configured END
		WHERE NOT EXISTS (SELECT 1 FROM capture_platform_backend WHERE id = 1)
		ON CONFLICT (id) DO NOTHING`,
		map[string]any{"p": capture.DestinationPlatform, "s3": "s3", "configured": configured}).Error; err != nil {
		return "", err
	}
	owner, err := r.PlatformBackend(ctx)
	if err == nil && owner == "" {
		err = errors.New("capture platform backend record missing after claim")
	}
	return owner, err
}

func (r *Repository) GetSettings(ctx context.Context, orgID uint) (capture.Settings, error) {
	var rows []settingsRow
	if err := r.db.WithContext(ctx).Raw(`SELECT * FROM org_capture_settings WHERE organization_id = ?`, orgID).Scan(&rows).Error; err != nil {
		return capture.Settings{}, err
	}
	if len(rows) == 0 {
		return capture.Settings{}, capture.ErrNotFound
	}
	return rows[0].domain(), nil
}

func (r *Repository) UpsertSettings(ctx context.Context, s capture.Settings) (capture.Settings, error) {
	err := r.db.WithContext(ctx).Exec(`
INSERT INTO org_capture_settings (organization_id, mode, images, raw_sse, retention_days, member_opt_out_allowed,
    member_self_export, require_tag, redact, default_tags, updated_by, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, now())
ON CONFLICT (organization_id) DO UPDATE SET mode = EXCLUDED.mode, images = EXCLUDED.images, raw_sse = EXCLUDED.raw_sse,
    retention_days = EXCLUDED.retention_days, member_opt_out_allowed = EXCLUDED.member_opt_out_allowed,
    member_self_export = EXCLUDED.member_self_export,
    require_tag = EXCLUDED.require_tag, redact = EXCLUDED.redact, default_tags = EXCLUDED.default_tags,
    updated_by = EXCLUDED.updated_by, updated_at = now()`,
		s.OrganizationID, string(s.Mode), string(s.Images), s.RawSSE, s.RetentionDays, s.MemberOptOutAllowed,
		s.MemberSelfExport, s.RequireTag, s.Redact, pq.StringArray(s.DefaultTags), s.UpdatedBy).Error
	if err != nil {
		return capture.Settings{}, err
	}
	return r.GetSettings(ctx, s.OrganizationID)
}

func (r *Repository) AddDropped(ctx context.Context, counts map[uint]int64) error {
	for org, n := range counts {
		if err := r.db.WithContext(ctx).Exec(`
INSERT INTO org_capture_settings (organization_id, dropped_count) VALUES (?, ?)
ON CONFLICT (organization_id) DO UPDATE SET dropped_count = org_capture_settings.dropped_count + EXCLUDED.dropped_count`,
			org, n).Error; err != nil {
			return err
		}
	}
	return nil
}

type destinationRow struct {
	OrganizationID   uint
	Bucket           string
	Region           string
	Endpoint         string
	Prefix           string
	PathStyle        bool
	AccessKeyID      string
	SecretCiphertext string
	KeyID            string
	VerifiedAt       *time.Time
	LastError        *string
	UpdatedAt        time.Time
}

func (r *Repository) GetDestination(ctx context.Context, orgID uint) (capture.Destination, error) {
	var rows []destinationRow
	if err := r.db.WithContext(ctx).Raw(`SELECT * FROM org_capture_destinations WHERE organization_id = ?`, orgID).Scan(&rows).Error; err != nil {
		return capture.Destination{}, err
	}
	if len(rows) == 0 {
		return capture.Destination{}, capture.ErrNotFound
	}
	d := rows[0]
	return capture.Destination{OrganizationID: d.OrganizationID, Bucket: d.Bucket, Region: d.Region, Endpoint: d.Endpoint,
		Prefix: d.Prefix, PathStyle: d.PathStyle, AccessKeyID: d.AccessKeyID, SecretCiphertext: d.SecretCiphertext,
		KeyID: d.KeyID, VerifiedAt: d.VerifiedAt, LastError: d.LastError, UpdatedAt: d.UpdatedAt}, nil
}

func (r *Repository) UpsertDestination(ctx context.Context, d capture.Destination) error {
	return r.db.WithContext(ctx).Exec(`
INSERT INTO org_capture_destinations (organization_id, bucket, region, endpoint, prefix, path_style, access_key_id,
    secret_ciphertext, key_id, verified_at, last_error, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, now())
ON CONFLICT (organization_id) DO UPDATE SET bucket = EXCLUDED.bucket, region = EXCLUDED.region, endpoint = EXCLUDED.endpoint,
    prefix = EXCLUDED.prefix, path_style = EXCLUDED.path_style, access_key_id = EXCLUDED.access_key_id,
    secret_ciphertext = EXCLUDED.secret_ciphertext, key_id = EXCLUDED.key_id, verified_at = NULL, last_error = NULL,
    updated_at = now()`,
		d.OrganizationID, d.Bucket, d.Region, d.Endpoint, d.Prefix, d.PathStyle, d.AccessKeyID, d.SecretCiphertext, d.KeyID).Error
}

func (r *Repository) DeleteDestination(ctx context.Context, orgID uint) error {
	return r.db.WithContext(ctx).Exec(`DELETE FROM org_capture_destinations WHERE organization_id = ?`, orgID).Error
}

func (r *Repository) MarkDestinationVerified(ctx context.Context, orgID uint, verifiedAt time.Time, lastError *string) error {
	var v *time.Time
	if !verifiedAt.IsZero() {
		v = &verifiedAt
	}
	return r.db.WithContext(ctx).Exec(`UPDATE org_capture_destinations SET verified_at = COALESCE(?, verified_at), last_error = ? WHERE organization_id = ?`,
		v, lastError, orgID).Error
}

// ── outbox ──────────────────────────────────────────────────────────────────

func (r *Repository) InsertOutbox(ctx context.Context, rows []capture.Built) error {
	if len(rows) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`INSERT INTO capture_outbox (execution_id, organization_id, destination, object_key, payload, blocks, index_row) VALUES `)
	args := make([]any, 0, len(rows)*7)
	for i, b := range rows {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("(?, ?, ?, ?, ?, ?, ?::jsonb)")
		idx, err := json.Marshal(b.Index)
		if err != nil {
			return err
		}
		var sidecar any
		if len(b.Sidecar) > 0 {
			sidecar = b.Sidecar
		}
		args = append(args, b.ExecutionID, b.OrganizationID, b.Destination, b.ObjectKey, b.Payload, sidecar, string(idx))
	}
	sb.WriteString(" ON CONFLICT (execution_id) DO NOTHING")
	return r.db.WithContext(ctx).Exec(sb.String(), args...).Error
}

type outboxRow struct {
	ID             int64
	ExecutionID    string
	OrganizationID uint
	Destination    string
	ObjectKey      string
	Payload        []byte
	Blocks         []byte
	IndexRow       []byte
	Attempts       int
}

func (r *Repository) ClaimOutbox(ctx context.Context, limit int, lease time.Duration) ([]capture.OutboxRow, error) {
	var rows []outboxRow
	err := r.db.WithContext(ctx).Raw(`
WITH due AS (
    SELECT id FROM capture_outbox
     WHERE dead_lettered_at IS NULL AND next_attempt_at <= now()
     ORDER BY next_attempt_at
     LIMIT ? FOR UPDATE SKIP LOCKED)
UPDATE capture_outbox o SET next_attempt_at = now() + (? * interval '1 second')
  FROM due WHERE o.id = due.id
RETURNING o.id, o.execution_id, o.organization_id, o.destination, o.object_key, o.payload, o.blocks, o.index_row, o.attempts`,
		limit, int(lease.Seconds())).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]capture.OutboxRow, 0, len(rows))
	for _, row := range rows {
		var idx capture.IndexRow
		if err := json.Unmarshal(row.IndexRow, &idx); err != nil {
			return nil, fmt.Errorf("outbox %d index row: %w", row.ID, err)
		}
		out = append(out, capture.OutboxRow{ID: row.ID, ExecutionID: row.ExecutionID, OrganizationID: row.OrganizationID,
			Destination: row.Destination, ObjectKey: row.ObjectKey, Payload: row.Payload, Sidecar: row.Blocks,
			Index: idx, Attempts: row.Attempts})
	}
	return out, nil
}

func (r *Repository) CompleteOutbox(ctx context.Context, row capture.OutboxRow, shas []string, sizes map[string]int) error {
	i := row.Index
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := tx.Exec(`
INSERT INTO capture_records (execution_id, organization_id, user_id, team_id, api_key_id, launch_id, client_session_id, run_id,
    route, dialect, model_requested, model_upstream, provider, client_name, workload_class, tags, tags_rejected, capture_mode,
    status, upstream_status, error_class, finish_reason, stream, partial, truncated, content_omitted, reassembly_error,
    prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, duration_ms, ttft_ms, request_bytes,
    response_bytes, redactions, block_count, storage_provider, bucket, object_key, stored_bytes, preview_text, preview,
    created_at, uploaded_at, expires_at)
VALUES (?, ?, NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''),
    ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?,
    ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''),
    ?, ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), to_tsvector('simple', ?),
    ?, now(), ?)
ON CONFLICT (execution_id) DO NOTHING`,
			i.ExecutionID, i.OrganizationID, i.UserID, i.TeamID, i.APIKeyID, i.LaunchID, i.ClientSessionID, i.RunID,
			i.Route, i.Dialect, i.ModelRequested, i.ModelUpstream, i.Provider, i.ClientName, i.WorkloadClass, pq.StringArray(i.Tags), i.TagsRejected, string(i.CaptureMode),
			i.Status, i.UpstreamStatus, i.ErrorClass, i.FinishReason, i.Stream, i.Partial, i.Truncated, i.ContentOmitted, i.ReassemblyError,
			i.PromptTokens, i.CompletionTokens, i.CacheReadTokens, i.CacheCreationTokens, i.DurationMS, i.TTFTMS, i.RequestBytes,
			i.ResponseBytes, i.Redactions, i.BlockCount, i.StorageProvider, i.Bucket, i.ObjectKey, i.StoredBytes, i.PreviewText, i.PreviewText,
			i.CreatedAt, i.ExpiresAt).Error
		if err != nil {
			return err
		}
		if len(shas) > 0 {
			var sb strings.Builder
			sb.WriteString(`INSERT INTO capture_blocks (organization_id, storage_provider, sha256, bytes) VALUES `)
			ordered := append([]string(nil), shas...)
			sort.Strings(ordered)
			args := make([]any, 0, len(ordered)*4)
			for n, h := range ordered {
				if n > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(?, ?, ?, ?)")
				args = append(args, row.OrganizationID, row.Destination, h, sizes[h])
			}
			sb.WriteString(` ON CONFLICT (organization_id, storage_provider, sha256) DO UPDATE SET last_seen = now()`)
			if err := tx.Exec(sb.String(), args...).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`DELETE FROM capture_outbox WHERE id = ?`, row.ID).Error
	})
}

func (r *Repository) FailOutbox(ctx context.Context, id int64, attempts int, next time.Time, lastError string, dead bool) error {
	q := `UPDATE capture_outbox SET attempts = ?, next_attempt_at = ?, last_error = ? WHERE id = ?`
	if dead {
		q = `UPDATE capture_outbox SET attempts = ?, next_attempt_at = ?, last_error = ?, dead_lettered_at = now() WHERE id = ?`
	}
	return r.db.WithContext(ctx).Exec(q, attempts, next, lastError, id).Error
}

func (r *Repository) RetryDeadLetters(ctx context.Context, orgID uint) (int64, error) {
	res := r.db.WithContext(ctx).Exec(`UPDATE capture_outbox SET dead_lettered_at = NULL, attempts = 0, next_attempt_at = now()
 WHERE organization_id = ? AND dead_lettered_at IS NOT NULL`, orgID)
	return res.RowsAffected, res.Error
}

func (r *Repository) OutboxBytes(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Raw(`SELECT pg_total_relation_size('capture_outbox')`).Scan(&n).Error
	return n, err
}

func (r *Repository) KnownBlocks(ctx context.Context, orgID uint, provider string, shas []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(shas) == 0 {
		return out, nil
	}
	var found []string
	err := r.db.WithContext(ctx).Raw(`SELECT sha256 FROM capture_blocks WHERE organization_id = ? AND storage_provider = ? AND sha256 = ANY(?)`,
		orgID, provider, pq.StringArray(shas)).Scan(&found).Error
	for _, h := range found {
		out[h] = true
	}
	return out, err
}

func (r *Repository) Stats(ctx context.Context, orgID uint) (capture.Stats, error) {
	var s capture.Stats
	db := r.db.WithContext(ctx)
	if err := db.Raw(`SELECT
    count(*) FILTER (WHERE created_at > now() - interval '24 hours') AS records24h,
    count(*) FILTER (WHERE created_at > now() - interval '7 days') AS records7d,
    COALESCE(sum(stored_bytes) FILTER (WHERE created_at > now() - interval '7 days'), 0) AS stored_bytes7d,
    count(*) AS total_records,
    max(uploaded_at) AS last_upload_at
  FROM capture_records WHERE organization_id = ?`, orgID).Row().Scan(&s.Records24h, &s.Records7d, &s.StoredBytes7d, &s.TotalRecords, &s.LastUploadAt); err != nil {
		return s, err
	}
	if err := db.Raw(`SELECT
    count(*) FILTER (WHERE dead_lettered_at IS NULL),
    COALESCE(EXTRACT(EPOCH FROM now() - min(created_at) FILTER (WHERE dead_lettered_at IS NULL))::bigint, 0),
    count(*) FILTER (WHERE dead_lettered_at IS NOT NULL)
  FROM capture_outbox WHERE organization_id = ?`, orgID).Row().Scan(&s.Staged, &s.OldestStagedSec, &s.DeadLetters); err != nil {
		return s, err
	}
	var lastErr []string
	_ = db.Raw(`SELECT last_error FROM capture_outbox WHERE organization_id = ? AND dead_lettered_at IS NOT NULL ORDER BY dead_lettered_at DESC LIMIT 1`, orgID).Scan(&lastErr).Error
	if len(lastErr) > 0 {
		s.LastDeadError = &lastErr[0]
	}
	_ = db.Raw(`SELECT COALESCE(dropped_count, 0) FROM org_capture_settings WHERE organization_id = ?`, orgID).Scan(&s.Dropped).Error
	return s, nil
}

// ── retention ───────────────────────────────────────────────────────────────

type indexKeyRow struct {
	ExecutionID     string
	OrganizationID  uint
	StorageProvider string
	ObjectKey       string
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

func (k indexKeyRow) domain() capture.IndexRow {
	return capture.IndexRow{ExecutionID: k.ExecutionID, OrganizationID: k.OrganizationID, StorageProvider: k.StorageProvider,
		ObjectKey: k.ObjectKey, CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt}
}

// Expired walks expired records in (expires_at, execution_id) order after the
// cursor (capture_records_expiry); rows are deleted separately, once their
// objects are gone.
func (r *Repository) Expired(ctx context.Context, now time.Time, after capture.RecordCursor, limit int) ([]capture.IndexRow, error) {
	var rows []indexKeyRow
	err := r.db.WithContext(ctx).Raw(`SELECT execution_id, organization_id, storage_provider, object_key, created_at, expires_at
  FROM capture_records
 WHERE expires_at <= ? AND (expires_at, execution_id) > (?::timestamptz, ?)
 ORDER BY expires_at, execution_id LIMIT ?`, now, cursorTime(after), after.ID, limit).Scan(&rows).Error
	out := make([]capture.IndexRow, 0, len(rows))
	for _, k := range rows {
		out = append(out, k.domain())
	}
	return out, err
}

func (r *Repository) DeleteRecords(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Exec(`DELETE FROM capture_records WHERE execution_id = ANY(?)`, pq.StringArray(ids)).Error
}

// StaleBlocks walks stale blocks in primary-key order after the given block,
// so blocks kept after a failed object delete do not hide the rest.
func (r *Repository) StaleBlocks(ctx context.Context, now time.Time, after capture.StaleBlock, limit int) ([]capture.StaleBlock, error) {
	var rows []struct {
		OrganizationID  uint
		StorageProvider string
		Sha256          string
	}
	err := r.db.WithContext(ctx).Raw(`SELECT b.organization_id, b.storage_provider, b.sha256 FROM capture_blocks b
  LEFT JOIN org_capture_settings s ON s.organization_id = b.organization_id
 WHERE b.last_seen < ?::timestamptz - (COALESCE(s.retention_days, 90) * interval '1 day')
   AND (b.organization_id, b.storage_provider, b.sha256) > (?, ?, ?)
 ORDER BY b.organization_id, b.storage_provider, b.sha256
 LIMIT ?`, now, after.OrganizationID, after.StorageProvider, after.SHA256, limit).Scan(&rows).Error
	out := make([]capture.StaleBlock, 0, len(rows))
	for _, b := range rows {
		out = append(out, capture.StaleBlock{OrganizationID: b.OrganizationID, StorageProvider: b.StorageProvider, SHA256: b.Sha256})
	}
	return out, err
}

func (r *Repository) DeleteBlocks(ctx context.Context, blocks []capture.StaleBlock) error {
	for _, b := range blocks {
		if err := r.db.WithContext(ctx).Exec(`DELETE FROM capture_blocks WHERE organization_id = ? AND storage_provider = ? AND sha256 = ?`,
			b.OrganizationID, b.StorageProvider, b.SHA256).Error; err != nil {
			return err
		}
	}
	return nil
}

// RecordsInRange walks one organization's records created in [from, to) in
// (created_at, execution_id) order after the cursor (capture_records_org_time).
// It deletes nothing: Purge deletes the objects, then DeleteRecords the rows.
func (r *Repository) RecordsInRange(ctx context.Context, orgID uint, userID string, from, to time.Time, after capture.RecordCursor, limit int) ([]capture.IndexRow, error) {
	var rows []indexKeyRow
	// The user predicate is added only when a principal is named, so a scoped
	// purge walks capture_records_org_user_time instead of every
	// record of the organization in the range.
	where, args := "organization_id = ?", []any{orgID}
	if userID != "" {
		where, args = "organization_id = ? AND user_id = ?", []any{orgID, userID}
	}
	args = append(args, from, to, cursorTime(after), after.ID, limit)
	err := r.db.WithContext(ctx).Raw(`SELECT execution_id, organization_id, storage_provider, object_key, created_at, expires_at
  FROM capture_records
 WHERE `+where+` AND created_at >= ? AND created_at < ? AND (created_at, execution_id) > (?::timestamptz, ?)
 ORDER BY created_at, execution_id LIMIT ?`, args...).Scan(&rows).Error
	out := make([]capture.IndexRow, 0, len(rows))
	for _, k := range rows {
		out = append(out, k.domain())
	}
	return out, err
}

// cursorTime is the keyset start: the zero cursor starts before every row.
func cursorTime(c capture.RecordCursor) time.Time {
	if c.At.IsZero() {
		return time.Unix(0, 0).UTC().AddDate(-100, 0, 0)
	}
	return c.At
}

// ErrNoRows is returned by read helpers when nothing matched.
var ErrNoRows = errors.New("capturerepo: no rows")
