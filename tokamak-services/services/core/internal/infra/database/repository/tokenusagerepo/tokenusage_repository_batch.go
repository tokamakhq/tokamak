package tokenusagerepo

import (
	"context"
	"encoding/json"
	"fmt"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
)

// batchInsertColumns is every token_usage column the writer persists, in the
// exact order batchRowArgs emits values. created_at is explicit because raw
// SQL bypasses GORM's autoCreateTime.
var batchInsertColumns = []string{
	"user_id", "project_id", "organization_id", "team_id",
	"model", "provider", "routing_target",
	"prompt_tokens", "completion_tokens", "total_tokens",
	"cache_read_tokens", "cache_creation_tokens",
	"run_id", "cost_basis", "pricing_version", "routing_decision",
	"estimated_cost_usd", "provider_cost_usd", "request_id", "stream",
	"user_agent", "client_name", "source", "workload_class",
	"usage_limit_reservation_group_id",
	"api_key_id", "duration_ms", "time_to_first_token_ms",
	"status", "upstream_status", "error_class", "finish_reason", "usage_reported",
	"credential_source", "pool_credential_id",
	// Bring your own key: which org credential served the row and the
	// list value beside the internal price in estimated_cost_usd.
	"org_credential_id", "list_cost_usd",
	// Manual agent classification as admitted. Pinned by position in
	// batch_columns_test.go like execution_id, for the same reason.
	"agent_type", "agent_id", "agent_revision",
	// Client-attached identities Insights joins by. Pinned by position in
	// batch_columns_test.go: absent from this list they would silently be NULL
	// on every live row, exactly the execution_id failure below.
	"launch_id", "client_session_id", "upstream_request_id",
	// The one-hour part of cache_creation_tokens. Pinned by
	// position in batch_columns_test.go like the columns above.
	"cache_creation_1h_tokens",
	// Caller tags. Pinned by position in batch_columns_test.go.
	"tags",
	// execution_id is on the BATCH path too, and its absence here was the whole
	// A0 EX-3 fix failing to reach production. Submit() -> the batch writer ->
	// CreateBatchWithRollups is the real write path; the row-at-a-time Create is
	// the fallback. A column missing from this list is silently dropped — no
	// error, no NULL constraint to catch it — so every live row landed with
	// execution_id NULL while the synchronous path (and every test that used it)
	// wrote the value correctly.
	"execution_id",
	"created_at",
}

// CreateBatchWithRollups implements tokenusage.Repository.
func (r *TokenUsageGormRepository) CreateBatchWithRollups(ctx context.Context, usages []*tokenusage.TokenUsage) (int64, error) {
	if len(usages) == 0 {
		return 0, nil
	}

	// THE WRITE GOES THROUGH record_usage_batch, an owner-owned SECURITY DEFINER
	// procedure, rather than touching the tables directly.
	//
	// D2's usage-maintenance boundary revokes ALL DML on the rollups from the
	// runtime role. Its stated premise was that nothing writes them directly —
	// true when the AFTER INSERT triggers on token_usage maintained them, and
	// false since that schema change retired those triggers and moved the arithmetic here.
	// Writing them from this role would have been refused the moment the boundary
	// was installed: every usage write in production.
	//
	// Granting this role DML on the rollups would have fixed that and removed most
	// of what the boundary is for. Executing the same arithmetic as the OWNER
	// keeps both: the hot path works, and this role still cannot reach an
	// aggregate by any other route.
	//
	// The rows travel as jsonb because the column set has changed three times in
	// this train alone, and a procedure signature that changes with it is one every
	// caller has to be redeployed against in lockstep.
	payload, err := json.Marshal(batchPayload(usages))
	if err != nil {
		return 0, fmt.Errorf("tokenusagerepo: encode the usage batch: %w", err)
	}

	// SET LOCAL still, and inside the same transaction: the schema's guard refuses an
	// undeclared bucket write regardless of which role makes it, and the procedure
	// is the declared writer rather than an exempt one.
	var inserted int64
	var receipt string
	for _, row := range usages {
		row.Inserted = false
	}
	// conn joins an ambient transaction (as a savepoint) when the caller holds
	// one: the database usage journal writes these rows and acknowledges its
	// entries in one transaction, so the two commit together or not at all.
	if err := r.conn(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL tokamak.usage_rollup_write = 'on'`).Error; err != nil {
			return err
		}
		if err := tx.Raw(`SELECT record_usage_batch(?::jsonb)`, string(payload)).Scan(&inserted).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT COALESCE(current_setting('tokamak.usage_inserted_execution_ids', true), '')`).Scan(&receipt).Error
	}); err != nil {
		return 0, err
	}
	var ids []string
	// Older schema versions have no receipt. All-new batches remain unambiguous.
	_ = json.Unmarshal([]byte(receipt), &ids)
	fresh := make(map[string]bool, len(ids))
	for _, id := range ids {
		fresh[id] = true
	}
	for _, row := range usages {
		row.Inserted = inserted == int64(len(usages))
		if row.ExecutionID != nil && fresh[*row.ExecutionID] {
			row.Inserted = true
			delete(fresh, *row.ExecutionID) // repeated identities within a batch count once
		}
	}
	return inserted, nil
}

// batchRowArgs returns one row's values in batchInsertColumns order. Nil
// pointers become NULLs.
func batchRowArgs(u *tokenusage.TokenUsage) []any {
	return []any{
		u.UserID, u.ProjectID, u.OrganizationID, u.TeamID,
		u.Model, u.Provider, u.RoutingTarget,
		u.PromptTokens, u.CompletionTokens, u.TotalTokens,
		u.CacheReadTokens, u.CacheCreationTokens,
		u.RunID, u.CostBasis, u.PricingVersion, u.RoutingDecision,
		u.EstimatedCostUSD, u.ProviderCostUSD, u.RequestID, u.Stream,
		u.UserAgent, u.ClientName, u.Source, u.WorkloadClass,
		u.UsageLimitReservationGroupID,
		u.APIKeyID, u.DurationMS, u.TimeToFirstTokenMS,
		u.Status, u.UpstreamStatus, u.ErrorClass, u.FinishReason, u.UsageReported,
		u.CredentialSource, u.PoolCredentialID,
		u.OrgCredentialID, u.ListCostUSD,
		u.AgentType, u.AgentID, u.AgentRevision,
		u.LaunchID, u.ClientSessionID, u.UpstreamRequestID,
		u.CacheCreation1hTokens,
		u.Tags,
		u.ExecutionID,
		u.CreatedAt,
	}
}

// batchPayload renders a batch as the jsonb record_usage_batch decodes.
//
// The field names are the COLUMN names, because the procedure's
// jsonb_to_recordset names them: a rename on either side has to be a rename on
// both, and this is the one place that is visible.
func batchPayload(usages []*tokenusage.TokenUsage) []map[string]any {
	out := make([]map[string]any, 0, len(usages))
	for _, u := range usages {
		row := map[string]any{}
		args := batchRowArgs(u)
		for i, col := range batchInsertColumns {
			row[col] = args[i]
		}
		// routing_decision is already a JSON document. Carried as a Go string it
		// would be marshalled as a JSON STRING, and jsonb_to_recordset would
		// store a jsonb string holding escaped JSON — which every row written
		// through this path did, so `routing_decision -> 'key'` found nothing.
		// Raw bytes keep it an object. A value that is not valid JSON keeps the
		// old string encoding rather than failing the batch.
		if u.RoutingDecision != nil && json.Valid([]byte(*u.RoutingDecision)) {
			row["routing_decision"] = json.RawMessage(*u.RoutingDecision)
		}
		out = append(out, row)
	}
	return out
}
