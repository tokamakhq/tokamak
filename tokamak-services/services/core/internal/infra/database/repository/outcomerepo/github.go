package outcomerepo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/outcome"
)

func (r *Repository) MapGitHub(ctx context.Context, m outcome.GitHubMapping) error {
	checks, _ := json.Marshal(m.RequiredChecks)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`INSERT INTO github_installations(id,organization_id,approved_by,reporter_ns,required_checks) VALUES(?,?,?,?,?::jsonb) ON CONFLICT(id) DO NOTHING`, m.ID, m.OrganizationID, m.ApprovedBy, m.ReporterNS, string(checks))
		if res.Error != nil {
			return res.Error
		}
		var old struct {
			OrganizationID int64
			ReporterNS     string
			RequiredChecks string
		}
		if err := tx.Raw(`SELECT organization_id,reporter_ns,required_checks::text FROM github_installations WHERE id=?`, m.ID).Scan(&old).Error; err != nil {
			return err
		}
		var names []string
		_ = json.Unmarshal([]byte(old.RequiredChecks), &names)
		if old.OrganizationID != m.OrganizationID || old.ReporterNS != m.ReporterNS || fmt.Sprint(names) != fmt.Sprint(m.RequiredChecks) {
			return conflict(ctx, "installation already mapped with different approval")
		}
		return nil
	})
}
func (r *Repository) GitHubMapping(ctx context.Context, id int64) (outcome.GitHubMapping, error) {
	var m outcome.GitHubMapping
	var row struct {
		ID, OrganizationID, ApprovedBy int64
		ReporterNS                     string
		RequiredChecks                 string
	}
	res := r.db.WithContext(ctx).Raw(`SELECT id,organization_id,approved_by,reporter_ns,required_checks::text FROM github_installations WHERE id=?`, id).Scan(&row)
	if res.Error != nil {
		return m, res.Error
	}
	if row.ID == 0 {
		return m, gorm.ErrRecordNotFound
	}
	m.ID = row.ID
	m.OrganizationID = row.OrganizationID
	m.ApprovedBy = row.ApprovedBy
	m.ReporterNS = row.ReporterNS
	return m, json.Unmarshal([]byte(row.RequiredChecks), &m.RequiredChecks)
}
func (r *Repository) GitHubMappings(ctx context.Context, org int64) ([]outcome.GitHubMapping, error) {
	var rows []struct {
		ID, OrganizationID, ApprovedBy int64
		ReporterNS, RequiredChecks     string
	}
	if err := r.db.WithContext(ctx).Raw(`SELECT id,organization_id,approved_by,reporter_ns,required_checks::text FROM github_installations WHERE organization_id=? ORDER BY id`, org).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]outcome.GitHubMapping, 0, len(rows))
	for _, row := range rows {
		m := outcome.GitHubMapping{ID: row.ID, OrganizationID: row.OrganizationID, ApprovedBy: row.ApprovedBy, ReporterNS: row.ReporterNS}
		if err := json.Unmarshal([]byte(row.RequiredChecks), &m.RequiredChecks); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}
func (r *Repository) GitHubEvidence(ctx context.Context, org int64) ([]outcome.GitHubEvidence, error) {
	out := []outcome.GitHubEvidence{}
	err := r.db.WithContext(ctx).Raw(`SELECT e.* FROM github_pr_evidence e JOIN github_installations i ON i.id=e.installation_id WHERE i.organization_id=? ORDER BY e.refreshed_at DESC NULLS LAST LIMIT 100`, org).Scan(&out).Error
	return out, err
}
func (r *Repository) NoticeGitHub(ctx context.Context, n outcome.GitHubNotice) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`INSERT INTO github_deliveries(delivery_id,digest) VALUES(?,?) ON CONFLICT DO NOTHING`, n.DeliveryID, n.Digest)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			var digest string
			tx.Raw(`SELECT digest FROM github_deliveries WHERE delivery_id=?`, n.DeliveryID).Scan(&digest)
			if digest != n.Digest {
				return conflict(ctx, "delivery ID reused with different content")
			}
			return nil
		}
		var count int64
		if err := tx.Table("github_installations").Where("id=?", n.InstallationID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		if n.Deleted {
			return tx.Exec(`DELETE FROM github_installations WHERE id=?`, n.InstallationID).Error
		}
		for _, sha := range n.Reverts {
			if err := tx.Exec(`INSERT INTO github_reverts(installation_id,repository,merge_sha) VALUES(?,?,?) ON CONFLICT DO NOTHING`, n.InstallationID, n.Repository, sha).Error; err != nil {
				return err
			}
		}
		for _, pr := range n.PRs {
			if pr <= 0 {
				continue
			}
			if err := tx.Exec(`INSERT INTO github_evidence_queue(installation_id,repository,pr_number) VALUES(?,?,?) ON CONFLICT(installation_id,repository,pr_number) DO UPDATE SET revision=github_evidence_queue.revision+1`, n.InstallationID, n.Repository, pr).Error; err != nil {
				return err
			}
		}
		// Head-check notifications can omit PRs. Refresh known PRs for that repository.
		return tx.Exec(`INSERT INTO github_evidence_queue(installation_id,repository,pr_number) SELECT installation_id,repository,pr_number FROM github_pr_evidence WHERE installation_id=? AND repository=? ON CONFLICT(installation_id,repository,pr_number) DO UPDATE SET revision=github_evidence_queue.revision+1`, n.InstallationID, n.Repository).Error
	})
}
func (r *Repository) GitHubJobs(ctx context.Context) ([]outcome.GitHubJob, error) {
	jobs := []outcome.GitHubJob{}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Reconcile acceptance after the observation interval and update late costs.
		if err := tx.Exec(`INSERT INTO github_evidence_queue(installation_id,repository,pr_number) SELECT installation_id,repository,pr_number FROM github_pr_evidence WHERE refreshed_at<now()-interval '1 hour' OR refreshed_at IS NULL ON CONFLICT DO NOTHING`).Error; err != nil {
			return err
		}
		return tx.Raw(`WITH due AS (SELECT installation_id,repository,pr_number FROM github_evidence_queue WHERE available_at<=now() ORDER BY available_at FOR UPDATE SKIP LOCKED LIMIT 5) UPDATE github_evidence_queue q SET available_at=now()+interval '10 minutes' FROM due WHERE (q.installation_id,q.repository,q.pr_number)=(due.installation_id,due.repository,due.pr_number) RETURNING q.installation_id,q.repository,q.pr_number,q.revision`).Scan(&jobs).Error
	})
	return jobs, err
}
func (r *Repository) SaveGitHub(ctx context.Context, j outcome.GitHubJob, p outcome.GitHubSnapshot, now time.Time) (outcome.GitHubCheck, error) {
	var check outcome.GitHubCheck
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var m struct {
			OrganizationID, ApprovedBy int64
			ReporterNS                 string
		}
		if err := tx.Raw(`SELECT organization_id,approved_by,reporter_ns FROM github_installations WHERE id=? FOR UPDATE`, j.InstallationID).Scan(&m).Error; err != nil {
			return err
		}
		if m.OrganizationID == 0 {
			return gorm.ErrRecordNotFound
		}
		var reverted bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM github_reverts WHERE installation_id=? AND repository=? AND merge_sha=?)`, j.InstallationID, j.Repository, p.MergeSHA).Scan(&reverted).Error; err != nil {
			return err
		}
		state := outcome.GitHubAcceptance(p, reverted, now)
		external := fmt.Sprintf("%s#%d", j.Repository, j.PRNumber)
		ns := fmt.Sprintf("github:%d", j.InstallationID)
		raw, _ := json.Marshal(p)
		hash := fmt.Sprintf("%x", sha256.Sum256(raw))
		var o outcome.Outcome
		err := tx.Where("organization_id=? AND reporter_ns=? AND kind='pull_request' AND external_id=?", m.OrganizationID, ns, external).First(&o).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			o = outcome.Outcome{OrganizationID: m.OrganizationID, ReporterNS: ns, UserID: &m.ApprovedBy, Kind: "pull_request", Source: "github_app", ExternalID: &external, Repo: &j.Repository, Ref: &p.HeadSHA, OccurredAt: now, Revision: 1, Attribution: outcome.AttributionNone, AttributionState: "unlinked", AcceptanceStatus: state, PayloadHash: hash, RubricVersion: "github-merged-ci-no-revert-14d-v1", Metrics: outcome.Metrics{}, ExecutionIDs: pq.StringArray{}}
			if err := tx.Create(&o).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if o.AcceptanceStatus != state || o.PayloadHash != hash {
			o.Revision++
			o.PayloadHash = hash
			o.AcceptanceStatus = state
			o.Ref = &p.HeadSHA
			if err := tx.Save(&o).Error; err != nil {
				return err
			}
		}
		payload, _ := json.Marshal(map[string]any{"head_sha": p.HeadSHA, "acceptance_status": state, "rubric_version": o.RubricVersion})
		if err := tx.Exec(`INSERT INTO outcome_revisions(outcome_id,revision,actor,reason,payload) VALUES(?,?,?,'GitHub evidence refresh',?::jsonb) ON CONFLICT DO NOTHING`, o.ID, o.Revision, ns, string(payload)).Error; err != nil {
			return err
		}
		// Match the report and usage-batch parent lock order without changing
		// the received metadata used for the evidence hash.
		runIDs := append([]string(nil), p.RunIDs...)
		sort.Strings(runIDs)
		for _, id := range runIDs {
			var run outcome.Run
			if err := tx.Raw(`SELECT * FROM workload_runs WHERE id=? AND organization_id=? AND reporter_ns=? FOR UPDATE`, id, m.OrganizationID, m.ReporterNS).Scan(&run).Error; err != nil {
				return err
			}
			if run.ID == "" {
				continue
			}
			// A primary allocation is immutable, even for a trusted installation.
			var taken int64
			if err := tx.Raw(`SELECT count(*) FROM outcome_execution_allocations a JOIN workload_run_executions e ON e.execution_id=a.execution_id WHERE e.run_id=? AND a.outcome_id<>?`, id, o.ID).Scan(&taken).Error; err != nil {
				return err
			}
			if taken > 0 {
				continue
			}
			if err := tx.Exec(`INSERT INTO outcome_run_allocations(run_id,outcome_id) VALUES(?,?) ON CONFLICT DO NOTHING`, id, o.ID).Error; err != nil {
				return err
			}
			var owner int64
			tx.Raw(`SELECT outcome_id FROM outcome_run_allocations WHERE run_id=?`, id).Scan(&owner)
			if owner != o.ID {
				continue
			}
			if err := tx.Exec(`INSERT INTO outcome_execution_allocations(execution_id,outcome_id) SELECT execution_id,? FROM workload_run_executions WHERE run_id=? ON CONFLICT DO NOTHING`, o.ID, id).Error; err != nil {
				return err
			}
		}
		var linked int64
		tx.Table("outcome_run_allocations").Where("outcome_id=?", o.ID).Count(&linked)
		if linked > 0 {
			if err := tx.Exec(`UPDATE usage_outcomes SET attribution='runs',attribution_state='pending' WHERE id=?`, o.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO outcome_projection_queue(outcome_id) VALUES(?) ON CONFLICT(outcome_id) DO UPDATE SET enqueued_at=now()`, o.ID).Error; err != nil {
				return err
			}
			var costs []struct {
				CostBasis  string
				Amount     decimal.Decimal
				Executions int64
			}
			if err := tx.Raw(`SELECT u.cost_basis,sum(u.estimated_cost_usd) AS amount,count(*) AS executions FROM outcome_execution_allocations a JOIN token_usage u ON u.execution_id=a.execution_id WHERE a.outcome_id=? AND u.organization_id=? GROUP BY u.cost_basis`, o.ID, m.OrganizationID).Scan(&costs).Error; err != nil {
				return err
			}
			check.Summary = fmt.Sprintf("%d linked runs. Acceptance: %s. Inference cost evidence (USD; supplier estimates are not invoices):\n", linked, state)
			for _, c := range costs {
				check.Summary += fmt.Sprintf("- %s: %s (%d executions)\n", c.CostBasis, c.Amount.String(), c.Executions)
			}

			var attempts int64
			if err := tx.Raw(`SELECT count(*) FROM billing_attempt_providers WHERE execution_id IN (SELECT execution_id FROM outcome_execution_allocations WHERE outcome_id=?)`, o.ID).Scan(&attempts).Error; err != nil {
				return err
			}
			var models []string
			if err := tx.Raw(`SELECT DISTINCT u.model FROM token_usage u JOIN outcome_execution_allocations a ON a.execution_id=u.execution_id WHERE a.outcome_id=? AND u.organization_id=? ORDER BY u.model LIMIT 100`, o.ID, m.OrganizationID).Scan(&models).Error; err != nil {
				return err
			}
			if err := tx.Table("outcome_run_allocations").Where("outcome_id=?", o.ID).Order("run_id").Limit(100).Pluck("run_id", &check.RunIDs).Error; err != nil {
				return err
			}
			check.Summary += fmt.Sprintf("Provider attempts recorded: %d. Models: %s.\n", attempts, strings.Join(models, ", "))
			if len(costs) == 0 {
				check.Summary += "Usage pending; cost is unknown.\n"
			}
		}
		var revertAt *time.Time
		if reverted {
			revertAt = &now
		}
		if err := tx.Exec(`INSERT INTO github_pr_evidence(installation_id,repository,pr_number,head_sha,merge_sha,state,merged_at,reverted_at,ci_green,review_rounds,changes_requested,outcome_id,refreshed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(installation_id,repository,pr_number) DO UPDATE SET head_sha=excluded.head_sha,merge_sha=excluded.merge_sha,state=excluded.state,merged_at=excluded.merged_at,reverted_at=coalesce(github_pr_evidence.reverted_at,excluded.reverted_at),ci_green=excluded.ci_green,review_rounds=excluded.review_rounds,changes_requested=excluded.changes_requested,outcome_id=excluded.outcome_id,refreshed_at=excluded.refreshed_at`, j.InstallationID, j.Repository, j.PRNumber, p.HeadSHA, p.MergeSHA, state, p.MergedAt, revertAt, p.CIGreen, p.ReviewRounds, p.ChangesRequested, o.ID, now).Error; err != nil {
			return err
		}
		check.ExternalID = fmt.Sprintf("tokamak:%d:%s", m.OrganizationID, external)
		check.HeadSHA = p.HeadSHA
		return nil
	})
	return check, err
}
func (r *Repository) FinishGitHub(ctx context.Context, j outcome.GitHubJob, id int64, jobErr error) error {
	if jobErr != nil {
		return r.db.WithContext(ctx).Exec(`UPDATE github_evidence_queue SET attempts=attempts+1,last_error='GitHub refresh failed; retry scheduled',available_at=now()+make_interval(secs=>LEAST(3600,30*power(2,LEAST(attempts,7)))::integer) WHERE installation_id=? AND repository=? AND pr_number=?`, j.InstallationID, j.Repository, j.PRNumber).Error
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if id > 0 {
			if err := tx.Exec(`UPDATE github_pr_evidence SET check_id=? WHERE installation_id=? AND repository=? AND pr_number=?`, id, j.InstallationID, j.Repository, j.PRNumber).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`DELETE FROM github_evidence_queue WHERE installation_id=? AND repository=? AND pr_number=? AND revision=?`, j.InstallationID, j.Repository, j.PRNumber, j.Revision).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE github_evidence_queue SET available_at=now() WHERE installation_id=? AND repository=? AND pr_number=? AND revision<>?`, j.InstallationID, j.Repository, j.PRNumber, j.Revision).Error
	})
}
