package outcomerepo

import (
	"context"
	"errors"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"time"
	"tokamak/core/internal/domain/outcome"
)

const runUnavailableMessage = "run is unavailable to this reporter"

func (r *Repository) BeginRun(ctx context.Context, a outcome.Actor, in outcome.RunInput) (outcome.Run, error) {
	run := outcome.Run{OrganizationID: a.OrganizationID, ReporterNS: a.Namespace(), UserID: a.UserID, ExternalID: in.ExternalID, Workload: in.Workload, Acceptance: in.Acceptance, State: "running"}
	if a.APIKeyID != "" {
		run.APIKeyID = &a.APIKeyID
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO workload_definitions(organization_id,name,reporter_ns,owner_id,purpose,acceptance) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, a.OrganizationID, in.Workload, a.Namespace(), a.UserID, in.Workload, in.Acceptance).Error; err != nil {
			return err
		}
		var acceptance string
		if err := tx.Raw(`SELECT acceptance FROM workload_definitions WHERE organization_id=? AND name=? AND reporter_ns=?`, a.OrganizationID, in.Workload, a.Namespace()).Scan(&acceptance).Error; err != nil {
			return err
		}
		if acceptance != in.Acceptance {
			return conflict(ctx, "workload acceptance definition changed; use a versioned workload name")
		}

		if err := tx.Exec(`INSERT INTO workload_runs(organization_id,reporter_ns,user_id,api_key_id,external_id,workload,acceptance) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, a.OrganizationID, a.Namespace(), a.UserID, run.APIKeyID, in.ExternalID, in.Workload, in.Acceptance).Error; err != nil {
			return err
		}
		if err := tx.Where("organization_id=? AND reporter_ns=? AND external_id=?", a.OrganizationID, a.Namespace(), in.ExternalID).First(&run).Error; err != nil {
			return err
		}
		if run.Workload != in.Workload || run.Acceptance != in.Acceptance {
			return conflict(ctx, "run idempotency key has different inputs")
		}
		return nil
	})
	return run, err
}

// ReadRun allows an owner session to inspect its own API-key runs in this org.
// Admission and mutation remain bound to the original reporter namespace.
func (r *Repository) ReadRun(ctx context.Context, a outcome.Actor, id string) (outcome.RunReport, error) {
	out := outcome.RunReport{SchemaVersion: "tokamak.run.v1", Details: []outcome.RunExecution{}, Children: []outcome.ProviderChild{}, Costs: map[string]decimal.Decimal{}}
	db := r.db.WithContext(ctx)
	query := db.Where("id=? AND organization_id=?", id, a.OrganizationID)
	if a.APIKeyID != "" {
		query = query.Where("reporter_ns=?", a.Namespace())
	} else {
		query = query.Where("user_id=?", a.UserID)
	}
	if err := query.First(&out.Run).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return out, conflict(ctx, runUnavailableMessage)
		}
		return out, err
	}
	var rows []struct {
		CostBasis  string
		Cost       decimal.Decimal
		Tokens     int64
		Executions int64
		Supplier   decimal.Decimal
		Priced     int64
	}
	err := db.Raw(`SELECT u.cost_basis,sum(u.estimated_cost_usd) AS cost,sum(u.total_tokens) AS tokens,count(*) AS executions,
 coalesce(sum(u.provider_cost_usd),0) AS supplier,count(u.provider_cost_usd) AS priced
 FROM workload_run_executions e JOIN token_usage u ON u.execution_id=e.execution_id
 WHERE e.run_id=? AND u.organization_id=? AND u.created_at>=? AND u.created_at<? GROUP BY u.cost_basis`, id, a.OrganizationID, out.Run.StartedAt.Add(-time.Hour), out.Run.StartedAt.Add(32*24*time.Hour)).Scan(&rows).Error
	for _, row := range rows {
		out.Costs[row.CostBasis] = row.Cost
		out.Tokens += row.Tokens
		out.Executions += row.Executions
		out.SupplierEstimate = out.SupplierEstimate.Add(row.Supplier)
		out.PricedExecutions += row.Priced
	}

	if err != nil {
		return out, err
	}
	if err = db.Raw(`SELECT u.execution_id,u.model,u.provider,u.prompt_tokens,u.completion_tokens,u.cache_read_tokens,u.cache_creation_tokens,u.usage_reported,u.cost_basis,u.estimated_cost_usd,u.pricing_version,u.duration_ms,u.created_at FROM workload_run_executions e JOIN token_usage u ON u.execution_id=e.execution_id WHERE e.run_id=? AND u.organization_id=? AND u.created_at>=? AND u.created_at<? ORDER BY u.created_at,u.execution_id LIMIT 501`, id, a.OrganizationID, out.Run.StartedAt.Add(-time.Hour), out.Run.StartedAt.Add(32*24*time.Hour)).Scan(&out.Details).Error; err != nil {
		return out, err
	}
	if len(out.Details) > 500 {
		out.Details = out.Details[:500]
		out.DetailsTruncated = true
	}
	if err = db.Raw(`SELECT p.execution_id,p.child_seq,p.provider_key,p.provider_model,p.evidence_kind,p.outcome,p.billable,p.rated_actual,p.pricing_version FROM billing_attempt_providers p JOIN workload_run_executions e ON e.execution_id=p.execution_id WHERE e.run_id=? ORDER BY p.execution_id,p.child_seq LIMIT 1001`, id).Scan(&out.Children).Error; err != nil {
		return out, err
	}
	if len(out.Children) > 1000 {
		out.Children = out.Children[:1000]
		out.ChildrenTruncated = true
	}
	var states []struct{ AcceptanceStatus string }
	err = db.Raw(`SELECT o.acceptance_status FROM outcome_run_allocations a JOIN usage_outcomes o ON o.id=a.outcome_id WHERE a.run_id=? AND o.organization_id=?`, id, a.OrganizationID).Scan(&states).Error
	if len(states) > 0 {
		out.OutcomeStatus = &states[0].AcceptanceStatus
	}
	return out, err
}

func (r *Repository) EndRun(ctx context.Context, a outcome.Actor, id, state string) (outcome.RunReport, error) {
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`UPDATE workload_runs SET state=?,ended_at=coalesce(ended_at,now()) WHERE id=? AND organization_id=? AND reporter_ns=? AND state IN ('running',?)`, state, id, a.OrganizationID, a.Namespace(), state)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return conflict(ctx, "run cannot transition to that state")
		}
		return tx.Exec(`INSERT INTO outcome_projection_queue(outcome_id) SELECT outcome_id FROM outcome_run_allocations WHERE run_id=? ON CONFLICT(outcome_id) DO UPDATE SET enqueued_at=now()`, id).Error
	})
	if err != nil {
		return outcome.RunReport{}, err
	}
	return r.ReadRun(ctx, a, id)
}

func (r *Repository) LookupRun(ctx context.Context, a outcome.Actor, id string) (outcome.Run, error) {
	var run outcome.Run
	err := r.db.WithContext(ctx).Where("id=? AND organization_id=? AND reporter_ns=?", id, a.OrganizationID, a.Namespace()).First(&run).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return run, conflict(ctx, runUnavailableMessage)
	}
	return run, err
}
