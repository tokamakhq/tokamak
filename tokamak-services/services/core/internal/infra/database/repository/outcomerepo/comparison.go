package outcomerepo

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/outcome"
)

func (r *Repository) CreateExperiment(ctx context.Context, a outcome.Actor, e outcome.Experiment) (outcome.Experiment, error) {
	var out outcome.Experiment
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO workload_experiments(organization_id,owner_id,external_id,baseline,candidate,basis,slo_ms) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, a.OrganizationID, a.UserID, e.ExternalID, e.Baseline, e.Candidate, e.Basis, e.SLOMS).Error; err != nil {
			return err
		}
		if err := tx.Where("organization_id=? AND owner_id=? AND external_id=?", a.OrganizationID, a.UserID, e.ExternalID).First(&out).Error; err != nil {
			return err
		}
		if out.Baseline != e.Baseline || out.Candidate != e.Candidate || out.Basis != e.Basis || out.SLOMS != e.SLOMS {
			return conflict(ctx, "experiment definition is immutable")
		}
		return nil
	})
	return out, err
}
func (r *Repository) ReadExperiment(ctx context.Context, a outcome.Actor, id string) (outcome.Experiment, error) {
	var e outcome.Experiment
	err := r.db.WithContext(ctx).Where("id=? AND organization_id=? AND owner_id=?", id, a.OrganizationID, a.UserID).First(&e).Error
	return e, err
}
func (r *Repository) ExperimentRows(ctx context.Context, a outcome.Actor, e outcome.Experiment, workload string) ([]outcome.ComparisonRow, error) {
	// Run starts are collected for 90 days; the extra usage day covers requests
	// from a run started at the collection boundary without admitting later runs.
	rows := []outcome.ComparisonRow{}
	err := r.db.WithContext(ctx).Raw(`SELECT w.id,o.id AS outcome_id,coalesce(o.acceptance_status,'pending') AS acceptance,w.state,w.acceptance AS acceptance_definition,coalesce(o.rubric_version,'') AS rubric_version,
 coalesce(sum(u.estimated_cost_usd) FILTER(WHERE u.cost_basis=?),0) AS cost,count(u.execution_id) AS executions,
 count(u.execution_id) FILTER(WHERE u.cost_basis=? AND coalesce(u.pricing_version,'')<>'') AS priced,
 extract(epoch FROM (w.ended_at-w.started_at))*1000 AS duration_ms,
 coalesce(string_agg(DISTINCT u.model,',' ORDER BY u.model),'') AS models
 FROM workload_runs w LEFT JOIN token_usage u ON u.run_id=w.id AND u.organization_id=w.organization_id AND u.created_at>=? AND u.created_at<?
 LEFT JOIN outcome_run_allocations alloc ON alloc.run_id=w.id LEFT JOIN usage_outcomes o ON o.id=alloc.outcome_id
 WHERE w.organization_id=? AND w.user_id=? AND w.workload=? AND w.started_at>=? AND w.started_at<?
 GROUP BY w.id,o.id ORDER BY w.started_at LIMIT 10001`, e.Basis, e.Basis, e.CreatedAt, e.CreatedAt.Add(91*24*time.Hour), a.OrganizationID, a.UserID, workload, e.CreatedAt, e.CreatedAt.Add(90*24*time.Hour)).Scan(&rows).Error
	if len(rows) > 10000 {
		return nil, conflict(ctx, "experiment exceeds 10000-run comparison bound")
	}
	return rows, err
}

func (r *Repository) PromoteExperiment(ctx context.Context, a outcome.Actor, c outcome.Comparison) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT 1 FROM usage_outcomes WHERE id IN (SELECT alloc.outcome_id FROM outcome_run_allocations alloc JOIN workload_runs w ON w.id=alloc.run_id WHERE w.organization_id=? AND w.user_id=? AND w.workload IN (?,?) AND w.started_at>=?) ORDER BY id FOR UPDATE`, a.OrganizationID, a.UserID, c.Experiment.Baseline, c.Experiment.Candidate, c.Experiment.CreatedAt).Error; err != nil {
			return err
		}
		tr := NewRepository(tx)
		b, err := tr.ExperimentRows(ctx, a, c.Experiment, c.Experiment.Baseline)
		if err != nil {
			return err
		}
		candidate, err := tr.ExperimentRows(ctx, a, c.Experiment, c.Experiment.Candidate)
		if err != nil {
			return err
		}
		current := outcome.CompareCohorts(c.Experiment, b, candidate)
		if !current.Promotable {
			return conflict(ctx, "comparison evidence changed before promotion")
		}
		ids := []string{}
		for _, row := range append(b, candidate...) {
			ids = append(ids, row.ID)
		}
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		return tx.Exec(`UPDATE workload_experiments SET promoted_at=now(),promoted_by=?,evidence=?::jsonb,included_run_ids=?::uuid[] WHERE id=? AND organization_id=? AND owner_id=?`, a.UserID, string(data), pq.Array(ids), c.Experiment.ID, a.OrganizationID, a.UserID).Error
	})
}
func (r *Repository) ApprovedModels(ctx context.Context, a outcome.Actor, workload string) ([]string, error) {
	var models string
	err := r.db.WithContext(ctx).Raw(`SELECT evidence->'candidate'->'run_details'->0->>'models' FROM workload_experiments WHERE organization_id=? AND owner_id=? AND candidate=? AND promoted_at>now()-interval '30 days' ORDER BY promoted_at DESC LIMIT 1`, a.OrganizationID, a.UserID, workload).Scan(&models).Error
	if models == "" {
		return nil, err
	}
	return strings.Split(models, ","), err
}
