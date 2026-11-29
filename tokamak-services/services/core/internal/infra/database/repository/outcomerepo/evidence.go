package outcomerepo

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"sort"
	"strconv"
	"time"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/outcome"
)

func conflict(ctx context.Context, msg string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeConflict, msg, nil, "cbe37de5-6804-49ad-a665-9f32418c35e8")
}

func (r *Repository) Upsert(ctx context.Context, o *outcome.Outcome) (bool, error) {
	// Report validation enforces this too; independent sorted lock passes are
	// safe only while run and execution linkage remain mutually exclusive.
	if len(o.RunIDs) > 0 && len(o.ExecutionIDs) > 0 {
		return false, conflict(ctx, "run and execution IDs must be used exclusively")
	}
	created := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO outcome_reporters(organization_id,namespace,user_id,api_key_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, o.OrganizationID, o.ReporterNS, o.UserID, o.APIKeyID).Error; err != nil {
			return err
		}
		// The namespace lock serializes first insert as well as amendments.
		if err := tx.Exec(`SELECT 1 FROM outcome_reporters WHERE organization_id=? AND namespace=? FOR UPDATE`, o.OrganizationID, o.ReporterNS).Error; err != nil {
			return err
		}
		var old outcome.Outcome
		found := gorm.ErrRecordNotFound
		if o.ExternalID != nil {
			found = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("organization_id=? AND reporter_ns=? AND kind=? AND external_id=?", o.OrganizationID, o.ReporterNS, o.Kind, *o.ExternalID).First(&old).Error
		}
		if found != nil && !errors.Is(found, gorm.ErrRecordNotFound) {
			return found
		}
		if found == nil {
			if old.PayloadHash == o.PayloadHash {
				*o = old
				return nil
			}
			if o.ExpectedRevision != old.Revision || o.RevisionReason == "" {
				return conflict(ctx, "amendment requires expected_revision and revision_reason")
			}
			o.ID = old.ID
			o.Revision = old.Revision + 1
			o.CreatedAt = old.CreatedAt
			if old.AttributionState != "exploratory" && o.Attribution == outcome.AttributionRuns {
				o.AttributedCostUSD = old.AttributedCostUSD
				o.AttributedTokens = old.AttributedTokens
				o.AttributedRequests = old.AttributedRequests
			}
			// Any amendment invalidates a previous verification until reviewed again.
			o.AcceptanceStatus = "reported"
		} else {
			created = true
			o.Revision = 1
		}
		o.UpdatedAt = time.Now().UTC()
		if err := tx.Omit("RunIDs", "ExpectedRevision", "RevisionReason").Save(o).Error; err != nil {
			return err
		}
		// Allocation is additive across revisions. Keep the reported order as evidence,
		// but acquire run locks in the same ascending order as usage batches.
		runIDs := append([]string(nil), o.RunIDs...)
		sort.Strings(runIDs)
		for _, id := range runIDs {
			var run outcome.Run
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND organization_id=? AND reporter_ns=?", id, o.OrganizationID, o.ReporterNS).First(&run).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return conflict(ctx, runUnavailableMessage)
				}
				return err
			}
			if err := tx.Exec(`INSERT INTO outcome_run_allocations(run_id,outcome_id) VALUES(?,?) ON CONFLICT DO NOTHING`, id, o.ID).Error; err != nil {
				return err
			}
			var owner int64
			if err := tx.Raw(`SELECT outcome_id FROM outcome_run_allocations WHERE run_id=?`, id).Scan(&owner).Error; err != nil {
				return err
			}
			if owner != o.ID {
				return conflict(ctx, "run already belongs to another outcome")
			}
			var ids []string
			if err := tx.Table("workload_run_executions").Where("run_id=?", id).Pluck("execution_id", &ids).Error; err != nil {
				return err
			}
			for _, exec := range ids {
				if err := allocate(ctx, tx, exec, o.ID); err != nil {
					return err
				}
			}
		}
		// Execution UUID order does not imply parent-run order. Lock the complete
		// parent set first, then order allocations without changing report evidence.
		executionIDs := append([]string(nil), o.ExecutionIDs...)
		sort.Strings(executionIDs)
		if len(executionIDs) > 0 {
			if err := tx.Exec(`SELECT 1 FROM workload_runs WHERE organization_id=? AND id IN (SELECT run_id FROM workload_run_executions WHERE execution_id=ANY(?::uuid[])) ORDER BY id FOR UPDATE`, o.OrganizationID, pq.Array(executionIDs)).Error; err != nil {
				return err
			}
		}
		for _, id := range executionIDs {
			var parentOwner int64
			if err := tx.Raw(`SELECT a.outcome_id FROM outcome_run_allocations a JOIN workload_run_executions e ON e.run_id=a.run_id WHERE e.execution_id=?`, id).Scan(&parentOwner).Error; err != nil {
				return err
			}
			if parentOwner != 0 && parentOwner != o.ID {
				return conflict(ctx, "execution belongs to another outcome's run")
			}
			// Explicit IDs must already be observed under the reporting principal.
			q := tx.Table("token_usage").Where("execution_id=? AND organization_id=?", id, o.OrganizationID)
			if o.APIKeyID != nil {
				q = q.Where("api_key_id=?", *o.APIKeyID)
			} else {
				q = q.Where("user_id=?", strconv.FormatInt(*o.UserID, 10))
			}
			var count int64
			if err := q.Count(&count).Error; err != nil {
				return err
			}
			if count != 1 {
				return conflict(ctx, "execution is unavailable to this reporter; use a run for pending usage")
			}
			if err := allocate(ctx, tx, id, o.ID); err != nil {
				return err
			}
		}
		if o.Attribution == outcome.AttributionExecutions {
			// Revisions add primary allocations; a new execution list may omit
			// earlier IDs. Return the complete durable total, not a stale snapshot
			// or just the newly submitted subset, before the async refresh runs.
			var total attributedRow
			if err := tx.Raw(`SELECT coalesce(sum(u.estimated_cost_usd),0) AS cost,coalesce(sum(u.total_tokens),0) AS tokens,count(*) AS requests FROM outcome_execution_allocations a JOIN token_usage u ON u.execution_id=a.execution_id WHERE a.outcome_id=? AND u.organization_id=?`, o.ID, o.OrganizationID).Scan(&total).Error; err != nil {
				return err
			}
			o.AttributedCostUSD, o.AttributedTokens, o.AttributedRequests = total.Cost, total.Tokens, total.Requests
			if err := tx.Model(&outcome.Outcome{}).Where("id=?", o.ID).Updates(map[string]any{"attributed_cost_usd": total.Cost, "attributed_tokens": total.Tokens, "attributed_requests": total.Requests}).Error; err != nil {
				return err
			}
		}
		if o.AttributionState != "exploratory" && o.Attribution != outcome.AttributionNone {
			if err := tx.Exec(`INSERT INTO outcome_projection_queue(outcome_id) VALUES(?) ON CONFLICT DO NOTHING`, o.ID).Error; err != nil {
				return err
			}
		}
		body, err := json.Marshal(o)
		if err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO outcome_revisions(outcome_id,revision,actor,reason,payload) VALUES(?,?,?,?,?::jsonb)`, o.ID, o.Revision, o.ReporterNS, o.RevisionReason, string(body)).Error
	})
	return created, err
}

func allocate(ctx context.Context, tx *gorm.DB, id string, outcomeID int64) error {
	if err := tx.Exec(`INSERT INTO outcome_execution_allocations(execution_id,outcome_id) VALUES(?,?) ON CONFLICT DO NOTHING`, id, outcomeID).Error; err != nil {
		return err
	}
	var owner int64
	if err := tx.Raw(`SELECT outcome_id FROM outcome_execution_allocations WHERE execution_id=?`, id).Scan(&owner).Error; err != nil {
		return err
	}
	if owner != outcomeID {
		return conflict(ctx, "execution already belongs to another primary outcome")
	}
	return nil
}

func (r *Repository) ReconcileOutcomes(ctx context.Context, limit int) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []int64
		// Reports lock their outcome before enqueueing. Claim outcomes in ID
		// order first, skipping active amendments, then lock the queue entries.
		if err := tx.Raw(`SELECT o.id FROM usage_outcomes o WHERE o.id IN (SELECT outcome_id FROM outcome_projection_queue ORDER BY enqueued_at,outcome_id LIMIT ?) ORDER BY o.id FOR UPDATE OF o SKIP LOCKED`, limit).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		// Keep late-usage enqueueing blocked through projection and deletion so
		// a notification arriving during this refresh survives as a new entry.
		if err := tx.Exec(`SELECT 1 FROM outcome_projection_queue WHERE outcome_id=ANY(?::bigint[]) ORDER BY outcome_id FOR UPDATE`, pq.Array(ids)).Error; err != nil {
			return err
		}
		for _, id := range ids {
			if err := tx.Exec(`UPDATE usage_outcomes o SET
    attributed_cost_usd=coalesce(s.cost,0),attributed_tokens=coalesce(s.tokens,0),attributed_requests=coalesce(s.requests,0),
    attribution_state=CASE WHEN EXISTS(SELECT 1 FROM outcome_run_allocations a JOIN workload_runs r ON r.id=a.run_id WHERE a.outcome_id=o.id AND r.state='running') THEN 'pending' ELSE 'complete' END
    FROM (SELECT sum(u.estimated_cost_usd) AS cost,sum(u.total_tokens) AS tokens,count(*) AS requests
     FROM outcome_execution_allocations a JOIN token_usage u ON u.execution_id=a.execution_id JOIN usage_outcomes own ON own.id=a.outcome_id
     WHERE a.outcome_id=? AND u.organization_id=own.organization_id) s WHERE o.id=?`, id, id).Error; err != nil {
				return err
			}
		}
		if len(ids) > 0 {
			return tx.Exec(`DELETE FROM outcome_projection_queue WHERE outcome_id=ANY(?::bigint[])`, pq.Array(ids)).Error
		}
		return nil
	})
}
