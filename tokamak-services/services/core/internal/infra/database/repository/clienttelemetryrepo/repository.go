package clienttelemetryrepo

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/clienttelemetry"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) clienttelemetry.Repository { return &Repository{db: db} }

// Store persists a batch of sanitized events and folds the ACCEPTED ones into
// the client_sessions projection, in one transaction so a session
// row never runs ahead of the events it summarises.
//
// Acceptance is decided by the event insert: ON CONFLICT DO NOTHING RETURNING
// id yields exactly the rows this call stored, so a replayed export (same
// fingerprints) folds nothing and the counters cannot double count.
func (r *Repository) Store(ctx context.Context, events []clienttelemetry.Event) error {
	if len(events) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	values := make([]string, 0, len(events))
	args := make([]interface{}, 0, len(events)*16)
	byID := make(map[string]int, len(events))
	for i, e := range events {
		var attrs interface{} = "{}"
		if len(e.Attrs) > 0 {
			raw, _ := json.Marshal(e.Attrs)
			attrs = string(raw)
		}
		kind := string(e.Kind)
		if kind == "" {
			kind = string(clienttelemetry.KindUnknown)
		}
		values = append(values, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?::jsonb,?,?::jsonb,?,?,?,?)")
		args = append(args, e.ID, e.Scope.OrganizationID, e.Scope.UserID, e.Scope.TeamID, e.Scope.APIKeyID, e.Signal, e.Client, e.Name, e.Operation, e.Model, e.OccurredAt, e.DurationMS, e.Failed, string(e.Data), nullable(e.SessionID), attrs,
			kind, nullable(e.LaunchID), nullable(e.PromptID), nullable(e.RequestRef))
		byID[e.ID] = i
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One PostgreSQL statement is atomic, including constraint failures. The
		// service's 2,000-record cap keeps parameters below PostgreSQL's 65,535 limit.
		var accepted []string
		if err := tx.Raw(`INSERT INTO client_telemetry_events
 (id,organization_id,user_id,team_id,api_key_id,signal,client_name,name,operation,model,occurred_at,duration_ms,failed,data,session_id,attrs,kind,launch_id,prompt_id,request_ref)
 VALUES `+strings.Join(values, ",")+` ON CONFLICT(id) DO NOTHING RETURNING id`, args...).Scan(&accepted).Error; err != nil {
			return err
		}
		if len(accepted) == 0 {
			return nil
		}
		fresh := make([]clienttelemetry.Event, 0, len(accepted))
		for _, id := range accepted {
			if i, ok := byID[id]; ok {
				fresh = append(fresh, events[i])
			}
		}
		if err := upsertSessions(tx, clientsessions.Fold(events[0].Scope, fresh)); err != nil {
			return err
		}
		return capturePrompts(tx, events[0].Scope, fresh)
	})
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "client telemetry persistence failed", "f26eff6c-fcce-4d9f-85da-a907fc231ab0")
	}
	return nil
}

func nullable(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// upsertSessions applies one batch's deltas: counters add, the window widens,
// a blank attribute fills and a set one is kept, models union. A row the
// reconciler built from requests alone (source 'api') that now receives
// telemetry under the same session id becomes 'mixed': both sides met.
func upsertSessions(tx *gorm.DB, deltas []clientsessions.Delta) error {
	for _, d := range deltas {
		models := pq.Array(d.Models)
		if d.Models == nil {
			models = pq.Array([]string{})
		}
		err := tx.Exec(`INSERT INTO client_sessions
 (id,organization_id,user_id,team_id,api_key_id,client_name,session_id,started_at,last_seen_at,
  start_type,terminal_type,entrypoint,app_version,repository,models,
  prompts,api_requests,api_errors,tool_results,tool_decisions,
  lines_added,lines_removed,commits,pull_requests,
  reported_input_tokens,reported_output_tokens,reported_cache_read_tokens,reported_cache_creation_tokens,
  reported_cost_usd,active_seconds,events,launch_id,source)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?::text[],?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'otel')
 ON CONFLICT (id) DO UPDATE SET
  started_at = LEAST(client_sessions.started_at, EXCLUDED.started_at),
  last_seen_at = GREATEST(client_sessions.last_seen_at, EXCLUDED.last_seen_at),
  team_id = COALESCE(client_sessions.team_id, EXCLUDED.team_id),
  api_key_id = COALESCE(client_sessions.api_key_id, EXCLUDED.api_key_id),
  launch_id = COALESCE(client_sessions.launch_id, EXCLUDED.launch_id),
  source = CASE WHEN client_sessions.source = 'api' THEN 'mixed' ELSE client_sessions.source END,
  client_name = CASE WHEN client_sessions.client_name = 'unknown' THEN EXCLUDED.client_name ELSE client_sessions.client_name END,
  start_type = CASE WHEN client_sessions.start_type = '' THEN EXCLUDED.start_type ELSE client_sessions.start_type END,
  terminal_type = CASE WHEN client_sessions.terminal_type = '' THEN EXCLUDED.terminal_type ELSE client_sessions.terminal_type END,
  entrypoint = CASE WHEN client_sessions.entrypoint = '' THEN EXCLUDED.entrypoint ELSE client_sessions.entrypoint END,
  app_version = CASE WHEN client_sessions.app_version = '' THEN EXCLUDED.app_version ELSE client_sessions.app_version END,
  repository = CASE WHEN client_sessions.repository = '' THEN EXCLUDED.repository ELSE client_sessions.repository END,
  models = (SELECT COALESCE(array_agg(DISTINCT m ORDER BY m), '{}'::text[]) FROM unnest(client_sessions.models || EXCLUDED.models) AS m),
  prompts = client_sessions.prompts + EXCLUDED.prompts,
  api_requests = client_sessions.api_requests + EXCLUDED.api_requests,
  api_errors = client_sessions.api_errors + EXCLUDED.api_errors,
  tool_results = client_sessions.tool_results + EXCLUDED.tool_results,
  tool_decisions = client_sessions.tool_decisions + EXCLUDED.tool_decisions,
  lines_added = client_sessions.lines_added + EXCLUDED.lines_added,
  lines_removed = client_sessions.lines_removed + EXCLUDED.lines_removed,
  commits = client_sessions.commits + EXCLUDED.commits,
  pull_requests = client_sessions.pull_requests + EXCLUDED.pull_requests,
  reported_input_tokens = client_sessions.reported_input_tokens + EXCLUDED.reported_input_tokens,
  reported_output_tokens = client_sessions.reported_output_tokens + EXCLUDED.reported_output_tokens,
  reported_cache_read_tokens = client_sessions.reported_cache_read_tokens + EXCLUDED.reported_cache_read_tokens,
  reported_cache_creation_tokens = client_sessions.reported_cache_creation_tokens + EXCLUDED.reported_cache_creation_tokens,
  reported_cost_usd = client_sessions.reported_cost_usd + EXCLUDED.reported_cost_usd,
  active_seconds = client_sessions.active_seconds + EXCLUDED.active_seconds,
  events = client_sessions.events + EXCLUDED.events,
  updated_at = now()`,
			d.ID, d.Scope.OrganizationID, d.Scope.UserID, d.Scope.TeamID, d.Scope.APIKeyID, d.Client, d.SessionID, d.StartedAt, d.LastSeenAt,
			d.StartType, d.TerminalType, d.Entrypoint, d.AppVersion, d.Repository, models,
			d.Prompts, d.APIRequests, d.APIErrors, d.ToolResults, d.ToolDecisions,
			d.LinesAdded, d.LinesRemoved, d.Commits, d.PullRequests,
			d.ReportedInputTokens, d.ReportedOutputTokens, d.ReportedCacheReadTokens, d.ReportedCacheCreationTokens,
			d.ReportedCostUSD, d.ActiveSeconds, d.Events, nullable(d.LaunchID),
		).Error
		if err != nil {
			return err
		}
	}
	return nil
}

// promptCaptureChunk bounds one capture INSERT. Six parameters per row keeps a
// full 2,000-record export far below PostgreSQL's 65,535-parameter limit.
const promptCaptureChunk = 500

// capturePrompts stores the prompt text of ACCEPTED user_prompt events whose
// organization opted into summaries (the service already blanked the text
// otherwise) in client_prompt_captures, keyed by the event so a
// replay writes nothing. It runs after upsertSessions so the session row the
// capture references exists in this transaction. A session that already has a
// summary is marked as having pending prompts so the summariser revisits it.
//
// Captures are inserted in bounded multi-row statements; RETURNING yields the
// session of each row actually stored, so conflicts still count nothing.
// Pending counters are bumped in sorted session order so concurrent ingests
// lock summary rows in one order.
func capturePrompts(tx *gorm.DB, scope clienttelemetry.Scope, events []clienttelemetry.Event) error {
	if scope.OrganizationID == nil || scope.UserID == 0 {
		return nil
	}
	pending := map[string]int{}
	values := make([]string, 0, min(len(events), promptCaptureChunk))
	args := make([]interface{}, 0, cap(values)*6)
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		var stored []string
		if err := tx.Raw(`INSERT INTO client_prompt_captures (event_id, organization_id, user_id, session_row_id, occurred_at, prompt)
 VALUES `+strings.Join(values, ",")+` ON CONFLICT (event_id) DO NOTHING RETURNING session_row_id`, args...).Scan(&stored).Error; err != nil {
			return err
		}
		for _, rowID := range stored {
			pending[rowID]++
		}
		values, args = values[:0], args[:0]
		return nil
	}
	for _, e := range events {
		if e.PromptText == "" || e.SessionID == "" {
			continue
		}
		values = append(values, "(?,?,?,?,?,?)")
		args = append(args, e.ID, *scope.OrganizationID, scope.UserID,
			clientsessions.RowID(*scope.OrganizationID, scope.UserID, e.SessionID), e.OccurredAt, e.PromptText)
		if len(values) == promptCaptureChunk {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	rowIDs := make([]string, 0, len(pending))
	for rowID := range pending {
		rowIDs = append(rowIDs, rowID)
	}
	sort.Strings(rowIDs)
	for _, rowID := range rowIDs {
		if err := tx.Exec(`UPDATE client_session_summaries SET prompts_pending = prompts_pending + ?, updated_at = now() WHERE session_row_id = ?`, pending[rowID], rowID).Error; err != nil {
			return err
		}
	}
	return nil
}

// MaxSamplesPerClientSignal bounds telemetry_vocabulary_samples per client and
// signal: enough to list a client's whole vocabulary, small enough that a
// misconfigured exporter cannot fill the table with random names.
const MaxSamplesPerClientSignal = 64

// RecordSamples implements clienttelemetry.SampleRecorder: a name seen again
// bumps its count; a new name is admitted only under the per-client bound.
// Best-effort by contract — the caller ignores the error.
func (r *Repository) RecordSamples(ctx context.Context, samples []clienttelemetry.Sample) error {
	if len(samples) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, s := range samples {
		if s.Name == "" || len(s.Name) > 96 || len(s.Client) > 32 {
			continue
		}
		kind := string(s.Kind)
		if kind == "" {
			kind = string(clienttelemetry.KindUnknown)
		}
		err := r.db.WithContext(ctx).Exec(`INSERT INTO telemetry_vocabulary_samples (client_name, signal, name, kind, seen)
 SELECT ?, ?, ?, ?, ?
  WHERE (SELECT COUNT(*) FROM telemetry_vocabulary_samples v WHERE v.client_name = ? AND v.signal = ?) < ?
     OR EXISTS (SELECT 1 FROM telemetry_vocabulary_samples v WHERE v.client_name = ? AND v.signal = ? AND v.name = ?)
 ON CONFLICT (client_name, signal, name) DO UPDATE SET
  seen = telemetry_vocabulary_samples.seen + EXCLUDED.seen, kind = EXCLUDED.kind, last_seen_at = now()`,
			s.Client, s.Signal, s.Name, kind, s.Count, s.Client, s.Signal, MaxSamplesPerClientSignal, s.Client, s.Signal, s.Name).Error
		if err != nil {
			return err
		}
	}
	return nil
}
