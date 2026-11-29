// Package guardrailrepo persists guardrail policies, bindings, settings and
// match events (domain/guardrail).
package guardrailrepo

import (
	"context"
	"encoding/json"

	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/infra/database/transaction"
)

// Repository implements guardrail.Repository.
type Repository struct {
	db *transaction.Database
}

var _ guardrail.Repository = (*Repository)(nil)

// NewRepository wires the repository.
func NewRepository(db *transaction.Database) *Repository { return &Repository{db: db} }

func (r *Repository) conn(ctx context.Context) *gorm.DB { return r.db.GetTx(ctx).WithContext(ctx) }

type policyRow struct {
	ID             int64
	PublicID       string
	OrganizationID uint
	Name           string
	Description    string
	Enabled        bool
	IsDefault      bool
	Rules          []byte
	// AllowUnscreenedVoice is guardrail_policies.allow_unscreened_voice.
	AllowUnscreenedVoice bool
	Version              int
	CreatedBy            string
	UpdatedBy            string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

func (row policyRow) toDomain() (guardrail.Policy, error) {
	p := guardrail.Policy{ID: row.ID, PublicID: row.PublicID, OrganizationID: row.OrganizationID, Name: row.Name,
		Description: row.Description, Enabled: row.Enabled, IsDefault: row.IsDefault, AllowUnscreenedVoice: row.AllowUnscreenedVoice, Version: row.Version,
		CreatedBy: row.CreatedBy, UpdatedBy: row.UpdatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
	if err := json.Unmarshal(row.Rules, &p.Rules); err != nil {
		return p, fmt.Errorf("guardrail %s: rules: %w", row.PublicID, err)
	}
	return p, nil
}

const policyColumns = `id, public_id, organization_id, name, description, enabled, is_default, rules,
	allow_unscreened_voice, version, created_by, updated_by, created_at, updated_at`

func uniqueViolation(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "SQLSTATE 23505") || strings.Contains(err.Error(), "duplicate key"))
}

func (r *Repository) ListPolicies(ctx context.Context, orgID uint) ([]guardrail.Policy, error) {
	var rows []policyRow
	if err := r.conn(ctx).Raw(`SELECT `+policyColumns+` FROM guardrail_policies WHERE organization_id = ?
		ORDER BY is_default DESC, name`, orgID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]guardrail.Policy, 0, len(rows))
	for _, row := range rows {
		p, err := row.toDomain()
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (r *Repository) GetPolicy(ctx context.Context, orgID uint, publicID string) (*guardrail.Policy, error) {
	var rows []policyRow
	if err := r.conn(ctx).Raw(`SELECT `+policyColumns+` FROM guardrail_policies WHERE organization_id = ? AND public_id = ?`,
		orgID, publicID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, guardrail.ErrNotFound
	}
	p, err := rows[0].toDomain()
	return &p, err
}

func (r *Repository) CreatePolicy(ctx context.Context, p *guardrail.Policy) error {
	rules, err := guardrail.MarshalRules(p.Rules)
	if err != nil {
		return err
	}
	return r.db.GetTx(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if p.IsDefault {
			if err := tx.Exec(`UPDATE guardrail_policies SET is_default = false WHERE organization_id = ? AND is_default`,
				p.OrganizationID).Error; err != nil {
				return err
			}
		}
		var row struct {
			ID        int64
			CreatedAt time.Time
		}
		if err := tx.Raw(`INSERT INTO guardrail_policies (public_id, organization_id, name, description, enabled, is_default,
			rules, allow_unscreened_voice, version, created_by, updated_by) VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, ?, 1, ?, ?) RETURNING id, created_at`,
			p.PublicID, p.OrganizationID, p.Name, p.Description, p.Enabled, p.IsDefault, string(rules), p.AllowUnscreenedVoice, p.CreatedBy, p.UpdatedBy).
			Scan(&row).Error; err != nil {
			if uniqueViolation(err) {
				return fmt.Errorf("%w: a guardrail named %q already exists", guardrail.ErrInvalid, p.Name)
			}
			return err
		}
		p.ID, p.CreatedAt, p.UpdatedAt = row.ID, row.CreatedAt, row.CreatedAt
		return tx.Exec(`INSERT INTO guardrail_policy_versions (policy_id, version, name, enabled, rules, allow_unscreened_voice, changed_by, change_note)
			VALUES (?, 1, ?, ?, ?::jsonb, ?, ?, 'created')`, p.ID, p.Name, p.Enabled, string(rules), p.AllowUnscreenedVoice, p.CreatedBy).Error
	})
}

func (r *Repository) UpdatePolicy(ctx context.Context, p *guardrail.Policy, expectVersion int, note string) error {
	rules, err := guardrail.MarshalRules(p.Rules)
	if err != nil {
		return err
	}
	return r.db.GetTx(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if p.IsDefault {
			if err := tx.Exec(`UPDATE guardrail_policies SET is_default = false WHERE organization_id = ? AND is_default AND id <> ?`,
				p.OrganizationID, p.ID).Error; err != nil {
				return err
			}
		}
		res := tx.Exec(`UPDATE guardrail_policies SET name = ?, description = ?, enabled = ?, is_default = ?, rules = ?::jsonb,
			allow_unscreened_voice = ?, version = ?, updated_by = ?, updated_at = now() WHERE id = ? AND organization_id = ? AND version = ?`,
			p.Name, p.Description, p.Enabled, p.IsDefault, string(rules), p.AllowUnscreenedVoice, p.Version, p.UpdatedBy, p.ID, p.OrganizationID, expectVersion)
		if res.Error != nil {
			if uniqueViolation(res.Error) {
				return fmt.Errorf("%w: a guardrail named %q already exists", guardrail.ErrInvalid, p.Name)
			}
			return res.Error
		}
		if res.RowsAffected == 0 {
			return guardrail.ErrConflict
		}
		var n *string
		if note != "" {
			n = &note
		}
		return tx.Exec(`INSERT INTO guardrail_policy_versions (policy_id, version, name, enabled, rules, allow_unscreened_voice, changed_by, change_note)
			VALUES (?, ?, ?, ?, ?::jsonb, ?, ?, ?)`, p.ID, p.Version, p.Name, p.Enabled, string(rules), p.AllowUnscreenedVoice, p.UpdatedBy, n).Error
	})
}

func (r *Repository) DeletePolicy(ctx context.Context, orgID uint, publicID string) error {
	res := r.conn(ctx).Exec(`DELETE FROM guardrail_policies WHERE organization_id = ? AND public_id = ?`, orgID, publicID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return guardrail.ErrNotFound
	}
	return nil
}

func (r *Repository) SetDefault(ctx context.Context, orgID uint, publicID, by string) error {
	return r.db.GetTx(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE guardrail_policies SET is_default = false WHERE organization_id = ? AND is_default`, orgID).Error; err != nil {
			return err
		}
		res := tx.Exec(`UPDATE guardrail_policies SET is_default = true, updated_by = ?, updated_at = now()
			WHERE organization_id = ? AND public_id = ?`, by, orgID, publicID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return guardrail.ErrNotFound
		}
		return nil
	})
}

func (r *Repository) History(ctx context.Context, orgID uint, publicID string) ([]guardrail.PolicyVersion, error) {
	var rows []struct {
		Version int
		Name    string
		Enabled bool
		Rules   []byte
		// AllowUnscreenedVoice is the version row's flag.
		AllowUnscreenedVoice bool
		ChangedBy            string
		ChangedAt            time.Time
		ChangeNote           *string
	}
	if err := r.conn(ctx).Raw(`SELECT v.version, v.name, v.enabled, v.rules, v.allow_unscreened_voice, v.changed_by, v.changed_at, v.change_note
		FROM guardrail_policy_versions v JOIN guardrail_policies p ON p.id = v.policy_id
		WHERE p.organization_id = ? AND p.public_id = ? ORDER BY v.version DESC`, orgID, publicID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		if _, err := r.GetPolicy(ctx, orgID, publicID); err != nil {
			return nil, err
		}
	}
	out := make([]guardrail.PolicyVersion, 0, len(rows))
	for _, row := range rows {
		v := guardrail.PolicyVersion{Version: row.Version, Name: row.Name, Enabled: row.Enabled,
			AllowUnscreenedVoice: row.AllowUnscreenedVoice, ChangedBy: row.ChangedBy, ChangedAt: row.ChangedAt}
		if row.ChangeNote != nil {
			v.ChangeNote = *row.ChangeNote
		}
		if err := json.Unmarshal(row.Rules, &v.Rules); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *Repository) ListBindings(ctx context.Context, orgID uint) ([]guardrail.Binding, error) {
	var rows []guardrail.Binding
	err := r.conn(ctx).Raw(`SELECT b.api_key_id, b.key_name, p.public_id AS policy_id, p.name AS policy_name, b.bound_by, b.bound_at
		FROM guardrail_key_bindings b JOIN guardrail_policies p ON p.id = b.policy_id
		WHERE b.organization_id = ? ORDER BY b.key_name, b.api_key_id`, orgID).Scan(&rows).Error
	return rows, err
}

func (r *Repository) Bind(ctx context.Context, orgID uint, apiKeyID, keyName, policyPublicID, by string) error {
	res := r.conn(ctx).Exec(`INSERT INTO guardrail_key_bindings (organization_id, api_key_id, key_name, policy_id, bound_by)
		SELECT ?, ?, ?, id, ? FROM guardrail_policies WHERE organization_id = ? AND public_id = ?
		ON CONFLICT (organization_id, api_key_id) DO UPDATE SET policy_id = EXCLUDED.policy_id, key_name = EXCLUDED.key_name,
			bound_by = EXCLUDED.bound_by, bound_at = now()`, orgID, apiKeyID, keyName, by, orgID, policyPublicID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return guardrail.ErrNotFound
	}
	return nil
}

func (r *Repository) Unbind(ctx context.Context, orgID uint, apiKeyID string) error {
	return r.conn(ctx).Exec(`DELETE FROM guardrail_key_bindings WHERE organization_id = ? AND api_key_id = ?`, orgID, apiKeyID).Error
}

type settingsRow struct {
	FailMode          string
	LogMatchedContent bool
	RetentionDays     int
	MaxScanBytes      int
	OnTruncate        string
	CloakKeyVersion   int
	CloakKeyRotatedAt *time.Time
	UpdatedBy         string
	UpdatedAt         time.Time
}

func (r *Repository) GetSettings(ctx context.Context, orgID uint) (*guardrail.Settings, error) {
	var rows []settingsRow
	if err := r.conn(ctx).Raw(`SELECT fail_mode, log_matched_content, retention_days, max_scan_bytes, on_truncate,
		cloak_key_version, cloak_key_rotated_at, updated_by, updated_at FROM org_guardrail_settings WHERE organization_id = ?`, orgID).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	s := guardrail.Settings{FailMode: row.FailMode, LogMatchedContent: row.LogMatchedContent, RetentionDays: row.RetentionDays,
		MaxScanBytes: row.MaxScanBytes, OnTruncate: row.OnTruncate, CloakKeyVersion: row.CloakKeyVersion,
		UpdatedBy: row.UpdatedBy, UpdatedAt: row.UpdatedAt}
	if row.CloakKeyRotatedAt != nil {
		s.CloakKeyRotatedAt = *row.CloakKeyRotatedAt
	}
	return &s, nil
}

func (r *Repository) SaveSettings(ctx context.Context, orgID uint, s guardrail.Settings) error {
	var rotated *time.Time
	if !s.CloakKeyRotatedAt.IsZero() {
		rotated = &s.CloakKeyRotatedAt
	}
	return r.conn(ctx).Exec(`INSERT INTO org_guardrail_settings (organization_id, fail_mode, log_matched_content, retention_days,
		max_scan_bytes, on_truncate, cloak_key_version, cloak_key_rotated_at, updated_by, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, now())
		ON CONFLICT (organization_id) DO UPDATE SET fail_mode = EXCLUDED.fail_mode, log_matched_content = EXCLUDED.log_matched_content,
			retention_days = EXCLUDED.retention_days, max_scan_bytes = EXCLUDED.max_scan_bytes, on_truncate = EXCLUDED.on_truncate,
			cloak_key_version = EXCLUDED.cloak_key_version, cloak_key_rotated_at = EXCLUDED.cloak_key_rotated_at,
			updated_by = EXCLUDED.updated_by, updated_at = now()`,
		orgID, s.FailMode, s.LogMatchedContent, s.RetentionDays, s.MaxScanBytes, s.OnTruncate, s.CloakKeyVersion, rotated, s.UpdatedBy).Error
}

func (r *Repository) GetPlatform(ctx context.Context) (*guardrail.PlatformSettings, error) {
	var rows []guardrail.PlatformSettings
	if err := r.conn(ctx).Raw(`SELECT enforcement, updated_by, updated_at FROM guardrail_platform_settings WHERE id = 1`).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

func (r *Repository) SavePlatform(ctx context.Context, s guardrail.PlatformSettings) error {
	return r.conn(ctx).Exec(`INSERT INTO guardrail_platform_settings (id, enforcement, updated_by, updated_at) VALUES (1, ?, ?, now())
		ON CONFLICT (id) DO UPDATE SET enforcement = EXCLUDED.enforcement, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		s.Enforcement, s.UpdatedBy).Error
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (r *Repository) InsertEvents(ctx context.Context, evs []guardrail.Event) error {
	if len(evs) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`INSERT INTO guardrail_events (public_id, organization_id, execution_id, api_key_id, user_id, team_id, client,
		policy_id, policy_name, policy_version, ruleset_version, rule_id, rule_type, entity, stage, action, match_count, json_path,
		route, model, score, sample, created_at) VALUES `)
	args := make([]any, 0, len(evs)*23)
	for i, e := range evs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
		var team *int64
		if e.TeamID > 0 {
			team = &e.TeamID
		}
		var pol *int64
		if e.PolicyID > 0 {
			pol = &e.PolicyID
		}
		args = append(args, e.PublicID, e.OrganizationID, nullable(e.ExecutionID), nullable(e.APIKeyID), nullable(e.UserID), team,
			nullable(e.Client), pol, e.PolicyName, e.PolicyVersion, e.RulesetVersion, e.RuleID, e.RuleType, e.Entity, e.Stage,
			e.Action, e.MatchCount, nullable(e.JSONPath), e.Route, nullable(e.Model), e.Score, nullable(e.Sample), e.CreatedAt)
	}
	sb.WriteString(` ON CONFLICT (public_id) DO NOTHING`)
	return r.conn(ctx).Exec(sb.String(), args...).Error
}

type eventRow struct {
	ID              int64
	PublicID        string
	ExecutionID     *string
	APIKeyID        *string
	UserID          *string
	TeamID          *int64
	Client          *string
	PolicyName      string
	PolicyVersion   int
	RulesetVersion  string
	RuleID          string
	RuleType        string
	Entity          string
	Stage           string
	Action          string
	MatchCount      int
	JSONPath        *string
	Route           string
	Model           *string
	Score           float64
	Sample          *string
	FalsePositiveBy *string
	FalsePositiveAt *time.Time
	CreatedAt       time.Time
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (r *Repository) ListEvents(ctx context.Context, orgID uint, f guardrail.EventFilter) ([]guardrail.Event, error) {
	q := `SELECT e.id, e.public_id, e.execution_id, e.api_key_id, e.user_id, e.team_id, e.client, e.policy_name, e.policy_version,
		e.ruleset_version, e.rule_id, e.rule_type, e.entity, e.stage, e.action, e.match_count, e.json_path, e.route, e.model, e.score,
		e.sample, e.false_positive_by, e.false_positive_at, e.created_at
		FROM guardrail_events e WHERE e.organization_id = ? AND e.created_at >= now() - make_interval(days => ?)`
	args := []any{orgID, f.Days}
	if f.PolicyID != "" {
		q += ` AND e.policy_id = (SELECT id FROM guardrail_policies WHERE organization_id = ? AND public_id = ?)`
		args = append(args, orgID, f.PolicyID)
	}
	for col, v := range map[string]string{"action": f.Action, "stage": f.Stage, "api_key_id": f.APIKeyID, "rule_id": f.RuleID} {
		if v != "" {
			q += ` AND e.` + col + ` = ?`
			args = append(args, v)
		}
	}
	if f.Before > 0 {
		q += ` AND e.id < ?`
		args = append(args, f.Before)
	}
	q += ` ORDER BY e.id DESC LIMIT ?`
	args = append(args, f.Limit)
	var rows []eventRow
	if err := r.conn(ctx).Raw(q, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]guardrail.Event, 0, len(rows))
	for _, row := range rows {
		e := guardrail.Event{ID: row.ID, PublicID: row.PublicID, ExecutionID: deref(row.ExecutionID), APIKeyID: deref(row.APIKeyID),
			UserID: deref(row.UserID), Client: deref(row.Client), PolicyName: row.PolicyName, PolicyVersion: row.PolicyVersion,
			RulesetVersion: row.RulesetVersion, RuleID: row.RuleID, RuleType: row.RuleType, Entity: row.Entity, Stage: row.Stage,
			Action: row.Action, MatchCount: row.MatchCount, JSONPath: deref(row.JSONPath), Route: row.Route, Model: deref(row.Model),
			Score: row.Score, Sample: deref(row.Sample), FalsePositive: row.FalsePositiveAt != nil, FPBy: deref(row.FalsePositiveBy),
			FPAt: row.FalsePositiveAt, CreatedAt: row.CreatedAt}
		if row.TeamID != nil {
			e.TeamID = *row.TeamID
		}
		out = append(out, e)
	}
	return out, nil
}

func (r *Repository) Stats(ctx context.Context, orgID uint, days int) (*guardrail.Stats, error) {
	st := &guardrail.Stats{Days: days, ByAction: map[string]int64{}, ByStage: map[string]int64{}, PerPolicy: map[string]int64{},
		Daily: []guardrail.DayCount{}, TopRules: []guardrail.RuleCount{}}
	db := r.conn(ctx)
	var byAction []struct {
		Action string
		Stage  string
		N      int64
	}
	if err := db.Raw(`SELECT action, stage, count(*) AS n FROM guardrail_events WHERE organization_id = ?
		AND created_at >= now() - make_interval(days => ?) GROUP BY action, stage`, orgID, days).Scan(&byAction).Error; err != nil {
		return nil, err
	}
	for _, a := range byAction {
		st.ByAction[a.Action] += a.N
		st.ByStage[a.Stage] += a.N
		st.Total += a.N
	}
	var daily []struct {
		Day    time.Time
		Action string
		N      int64
	}
	if err := db.Raw(`SELECT date_trunc('day', created_at) AS day, action, count(*) AS n FROM guardrail_events
		WHERE organization_id = ? AND created_at >= date_trunc('day', now()) - make_interval(days => ? - 1)
		GROUP BY 1, 2`, orgID, days).Scan(&daily).Error; err != nil {
		return nil, err
	}
	idx := map[string]int{}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for i := days - 1; i >= 0; i-- {
		d := today.AddDate(0, 0, -i).Format("2006-01-02")
		idx[d] = len(st.Daily)
		st.Daily = append(st.Daily, guardrail.DayCount{Day: d})
	}
	for _, d := range daily {
		i, ok := idx[d.Day.UTC().Format("2006-01-02")]
		if !ok {
			continue
		}
		switch d.Action {
		case "block":
			st.Daily[i].Block += d.N
		case "mask":
			st.Daily[i].Mask += d.N
		case "cloak":
			st.Daily[i].Cloak += d.N
		default:
			st.Daily[i].Flag += d.N
		}
	}
	if err := db.Raw(`SELECT policy_name AS policy, rule_id, entity, count(*) AS count FROM guardrail_events WHERE organization_id = ?
		AND created_at >= now() - make_interval(days => ?) GROUP BY 1, 2, 3 ORDER BY count DESC LIMIT 10`, orgID, days).
		Scan(&st.TopRules).Error; err != nil {
		return nil, err
	}
	var extra struct {
		Blocked int64
		FP      int64
	}
	// Blocked requests are INPUT blocks: refused before admission, never sent
	// to a provider and never charged. An output block was served (and is
	// charged for the tokens the provider produced), so it is not one.
	if err := db.Raw(`SELECT count(*) FILTER (WHERE action = 'block' AND stage = 'input') AS blocked,
		count(*) FILTER (WHERE false_positive_at IS NOT NULL) AS fp FROM guardrail_events
		WHERE organization_id = ? AND created_at >= now() - make_interval(days => ?)`, orgID, days).Scan(&extra).Error; err != nil {
		return nil, err
	}
	st.BlockedReqs, st.FalsePositives = extra.Blocked, extra.FP
	var perPolicy []struct {
		PublicID string
		N        int64
	}
	if err := db.Raw(`SELECT p.public_id, count(e.id) AS n FROM guardrail_policies p LEFT JOIN guardrail_events e ON e.policy_id = p.id
		AND e.created_at >= now() - make_interval(days => ?) WHERE p.organization_id = ? GROUP BY p.public_id`, days, orgID).
		Scan(&perPolicy).Error; err != nil {
		return nil, err
	}
	for _, p := range perPolicy {
		st.PerPolicy[p.PublicID] = p.N
	}
	return st, nil
}

func (r *Repository) MarkFalsePositive(ctx context.Context, orgID uint, publicID, by string, mark bool) error {
	var res *gorm.DB
	if mark {
		res = r.conn(ctx).Exec(`UPDATE guardrail_events SET false_positive_by = ?, false_positive_at = now()
			WHERE organization_id = ? AND public_id = ?`, by, orgID, publicID)
	} else {
		res = r.conn(ctx).Exec(`UPDATE guardrail_events SET false_positive_by = NULL, false_positive_at = NULL
			WHERE organization_id = ? AND public_id = ?`, orgID, publicID)
	}
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return guardrail.ErrNotFound
	}
	return nil
}

// PurgeEvents deletes events older than each organization's retention (30
// days for organizations without settings).
func (r *Repository) PurgeEvents(ctx context.Context, now time.Time) (int64, error) {
	res := r.conn(ctx).Exec(`DELETE FROM guardrail_events e USING (
			SELECT DISTINCT e2.organization_id, coalesce(s.retention_days, 30) AS days
			FROM guardrail_events e2 LEFT JOIN org_guardrail_settings s ON s.organization_id = e2.organization_id
			WHERE e2.created_at < ?::timestamptz - interval '1 day') k
		WHERE e.organization_id = k.organization_id AND e.created_at < ?::timestamptz - make_interval(days => k.days)`, now, now)
	return res.RowsAffected, res.Error
}

func (r *Repository) OrgSummaries(ctx context.Context, days int) ([]guardrail.OrgSummary, error) {
	db := r.conn(ctx)
	var base []struct {
		OrganizationID uint
		Name           string
		Policies       int
		Disabled       int
		DefaultPolicy  *string
		DefaultVersion *int
		BoundKeys      int
		FailMode       *string
		LastChangeAt   *time.Time
		LastChangeBy   *string
	}
	if err := db.Raw(`SELECT o.id AS organization_id, o.name,
			(SELECT count(*) FROM guardrail_policies p WHERE p.organization_id = o.id) AS policies,
			(SELECT count(*) FROM guardrail_policies p WHERE p.organization_id = o.id AND NOT p.enabled) AS disabled,
			(SELECT p.name FROM guardrail_policies p WHERE p.organization_id = o.id AND p.is_default) AS default_policy,
			(SELECT p.version FROM guardrail_policies p WHERE p.organization_id = o.id AND p.is_default) AS default_version,
			(SELECT count(*) FROM guardrail_key_bindings b WHERE b.organization_id = o.id) AS bound_keys,
			s.fail_mode,
			(SELECT max(p.updated_at) FROM guardrail_policies p WHERE p.organization_id = o.id) AS last_change_at,
			(SELECT p.updated_by FROM guardrail_policies p WHERE p.organization_id = o.id ORDER BY p.updated_at DESC LIMIT 1) AS last_change_by
		FROM organizations o LEFT JOIN org_guardrail_settings s ON s.organization_id = o.id
		WHERE EXISTS (SELECT 1 FROM guardrail_policies p WHERE p.organization_id = o.id)
		   OR coalesce((o.enabled_features ->> 'guardrails')::boolean, false)
		ORDER BY o.name`).Scan(&base).Error; err != nil {
		return nil, err
	}
	var counts []struct {
		OrganizationID uint
		Action         string
		Stage          string
		N              int64
	}
	if err := db.Raw(`SELECT organization_id, action, stage, count(*) AS n FROM guardrail_events
		WHERE created_at >= now() - make_interval(days => ?) GROUP BY 1, 2, 3`, days).Scan(&counts).Error; err != nil {
		return nil, err
	}
	out := make([]guardrail.OrgSummary, 0, len(base))
	pos := map[uint]int{}
	for _, b := range base {
		s := guardrail.OrgSummary{OrganizationID: b.OrganizationID, Name: b.Name, Policies: b.Policies, Disabled: b.Disabled,
			DefaultPolicy: deref(b.DefaultPolicy), BoundKeys: b.BoundKeys, FailMode: guardrail.FailOpen,
			ByAction: map[string]int64{}, ByStage: map[string]map[string]int64{"input": {}, "output": {}},
			LastChangeAt: b.LastChangeAt, LastChangeBy: deref(b.LastChangeBy)}
		if b.DefaultVersion != nil {
			s.DefaultVersion = *b.DefaultVersion
		}
		if b.FailMode != nil {
			s.FailMode = *b.FailMode
		}
		pos[b.OrganizationID] = len(out)
		out = append(out, s)
	}
	for _, c := range counts {
		i, ok := pos[c.OrganizationID]
		if !ok {
			continue
		}
		out[i].ByAction[c.Action] += c.N
		if out[i].ByStage[c.Stage] == nil {
			out[i].ByStage[c.Stage] = map[string]int64{}
		}
		out[i].ByStage[c.Stage][c.Action] += c.N
	}
	return out, nil
}
