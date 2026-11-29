package insightsummaryrepo

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/insightsummary"
)

// ClaimSession locks one candidate only for this short transaction. Holding the
// session row makes simultaneous selectors skip it, including before its first
// ownership row exists. ON CONFLICT rechecks the lease after any concurrent
// renewal; the database clock, not a replica's wall clock, grants ownership.
func (r *Repository) ClaimSession(ctx context.Context, req insightsummary.ClaimRequest) (*insightsummary.SessionClaim, error) {
	if req.Token == "" || len(req.Token) > 100 || req.Lease < time.Microsecond || req.Lease > insightsummary.SessionClaimLease {
		return nil, insightsummary.ErrInvalidClaim
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var claim *insightsummary.SessionClaim
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		where, orgJoin := "", ""
		args := []interface{}{}
		if req.SessionID != "" {
			where = " AND s.id = ?"
			args = append(args, req.SessionID)
		} else {
			where = " AND s.last_seen_at <= ?"
			args = append(args, req.QuietBefore)
		}
		if req.Filter.RequireOrganizationModel {
			orgJoin = " JOIN organizations o ON o.id = s.organization_id AND o.internal_model <> ''"
		}
		var candidates []struct {
			SessionID              string
			OrganizationID, UserID uint
		}
		err := tx.Raw(`SELECT s.id AS session_id, s.organization_id, s.user_id
 FROM client_sessions s`+orgJoin+` LEFT JOIN insights_summary_claims w ON w.session_row_id = s.id
 WHERE EXISTS (SELECT 1 FROM client_prompt_captures c WHERE c.session_row_id = s.id
   AND c.organization_id = s.organization_id AND c.user_id = s.user_id)
   AND (w.lease_until IS NULL OR w.lease_until <= clock_timestamp())
   AND (w.next_attempt_at IS NULL OR w.next_attempt_at <= clock_timestamp())`+where+`
 ORDER BY w.last_attempt_at ASC NULLS FIRST, s.last_seen_at, s.id
 LIMIT 1 FOR UPDATE OF s SKIP LOCKED`, args...).Scan(&candidates).Error
		if err != nil || len(candidates) == 0 {
			return err
		}
		c := candidates[0]
		var rows []insightsummary.SessionClaim
		err = tx.Raw(`INSERT INTO insights_summary_claims AS w
 (session_row_id, organization_id, user_id, owner_token, fence, attempts, claimed_at, lease_until, claim_deadline, last_attempt_at, next_attempt_at)
 VALUES (?, ?, ?, ?, 1, 1, statement_timestamp(), statement_timestamp() + ? * interval '1 microsecond',
   statement_timestamp() + ? * interval '1 microsecond', statement_timestamp(), statement_timestamp())
 ON CONFLICT (session_row_id) DO UPDATE SET owner_token = EXCLUDED.owner_token, fence = w.fence + 1,
   attempts = LEAST(w.attempts + 1, 32), claimed_at = EXCLUDED.claimed_at, lease_until = EXCLUDED.lease_until,
   claim_deadline = EXCLUDED.claim_deadline, last_attempt_at = EXCLUDED.last_attempt_at
 WHERE w.organization_id = EXCLUDED.organization_id AND w.user_id = EXCLUDED.user_id
   AND (w.lease_until IS NULL OR w.lease_until <= clock_timestamp()) AND w.next_attempt_at <= clock_timestamp()
 RETURNING session_row_id AS session_id, organization_id, user_id, owner_token AS token, fence, attempts AS attempt, lease_until`,
			c.SessionID, c.OrganizationID, c.UserID, req.Token, req.Lease.Microseconds(), insightsummary.MaxSessionClaimLifetime.Microseconds()).Scan(&rows).Error
		if err == nil && len(rows) > 0 {
			claim = &rows[0]
		}
		return err
	})
	if err != nil {
		return nil, repoError(ctx, err)
	}
	return claim, nil
}

const claimPredicate = `session_row_id = ? AND organization_id = ? AND user_id = ? AND owner_token = ? AND fence = ?
 AND lease_until > clock_timestamp() AND claim_deadline > clock_timestamp()`

func claimArgs(c insightsummary.SessionClaim) []interface{} {
	return []interface{}{c.SessionID, c.OrganizationID, c.UserID, c.Token, c.Fence}
}

func validClaim(c insightsummary.SessionClaim) bool {
	return c.SessionID != "" && c.OrganizationID > 0 && c.UserID > 0 && c.Token != "" && c.Fence > 0
}

func (r *Repository) RenewSessionClaim(ctx context.Context, c insightsummary.SessionClaim, lease time.Duration) (bool, error) {
	if !validClaim(c) || lease < time.Microsecond || lease > insightsummary.SessionClaimLease {
		return false, insightsummary.ErrInvalidClaim
	}
	args := append([]interface{}{lease.Microseconds()}, claimArgs(c)...)
	return r.updateClaim(ctx, `UPDATE insights_summary_claims
 SET lease_until = LEAST(clock_timestamp() + ? * interval '1 microsecond', claim_deadline) WHERE `+claimPredicate, args...)
}

func (r *Repository) ReleaseSessionClaim(ctx context.Context, c insightsummary.SessionClaim, retryAfter time.Duration) (bool, error) {
	if !validClaim(c) || retryAfter < 0 || retryAfter > insightsummary.SummaryRetryMax {
		return false, insightsummary.ErrInvalidClaim
	}
	args := append([]interface{}{retryAfter.Microseconds()}, claimArgs(c)...)
	return r.updateClaim(ctx, `UPDATE insights_summary_claims SET owner_token = NULL, lease_until = NULL, claimed_at = NULL, claim_deadline = NULL,
 next_attempt_at = clock_timestamp() + ? * interval '1 microsecond' WHERE `+claimPredicate, args...)
}

func (r *Repository) updateClaim(ctx context.Context, statement string, args ...interface{}) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var changed bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		res := tx.Exec(statement, args...)
		changed = res.RowsAffected == 1
		return res.Error
	})
	if err != nil {
		return false, repoError(ctx, err)
	}
	return changed, nil
}

// PutSessionSummary checks ownership under the same lock order as claiming:
// session first, ownership second. No provider work occurs in this transaction.
// A final expiry check rolls EVERYTHING back if the lease elapsed while writing.
func (r *Repository) PutSessionSummary(ctx context.Context, c insightsummary.SessionClaim, s *insightsummary.SessionSummary, consumed []int64) error {
	if !validClaim(c) || s == nil || s.SessionID != c.SessionID || s.OrganizationID != c.OrganizationID || s.UserID != c.UserID {
		return insightsummary.ErrInvalidClaim
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	requests, err := json.Marshal(s.Requests)
	if err != nil {
		return repoError(ctx, err)
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		var sessions []struct{ ID string }
		if err := tx.Raw(`SELECT id FROM client_sessions WHERE id = ? AND organization_id = ? AND user_id = ? FOR UPDATE`,
			c.SessionID, c.OrganizationID, c.UserID).Scan(&sessions).Error; err != nil {
			return err
		}
		if len(sessions) == 0 {
			return insightsummary.ErrClaimLost
		}
		var owned []struct{ Fence int64 }
		if err := tx.Raw(`SELECT fence FROM insights_summary_claims WHERE `+claimPredicate+` FOR UPDATE`, claimArgs(c)...).Scan(&owned).Error; err != nil {
			return err
		}
		if len(owned) == 0 {
			return insightsummary.ErrClaimLost
		}
		res := tx.Exec(`INSERT INTO client_session_summaries (session_row_id, organization_id, user_id, summary, themes, requests, prompts_covered, prompts_pending, model, generated_at, updated_at)
 VALUES (?,?,?,?,?::text[],?::jsonb,?,0,?,?,now())
 ON CONFLICT (session_row_id) DO UPDATE SET summary = EXCLUDED.summary, themes = EXCLUDED.themes, requests = EXCLUDED.requests,
   prompts_covered = EXCLUDED.prompts_covered, model = EXCLUDED.model, generated_at = EXCLUDED.generated_at, updated_at = now()
 WHERE client_session_summaries.organization_id = EXCLUDED.organization_id AND client_session_summaries.user_id = EXCLUDED.user_id`,
			c.SessionID, c.OrganizationID, c.UserID, s.Summary, pq.Array(nonNilStrings(s.Themes)), string(requests), s.PromptsCovered, s.Model, s.GeneratedAt)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return insightsummary.ErrInvalidClaim
		}
		if len(consumed) > 0 {
			if err := tx.Exec(`DELETE FROM client_prompt_captures WHERE session_row_id = ? AND organization_id = ? AND user_id = ? AND id = ANY(?::bigint[])`,
				c.SessionID, c.OrganizationID, c.UserID, pq.Array(consumed)).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`UPDATE client_session_summaries SET prompts_pending =
 (SELECT COUNT(*) FROM client_prompt_captures WHERE session_row_id = ? AND organization_id = ? AND user_id = ?)
 WHERE session_row_id = ? AND organization_id = ? AND user_id = ?`,
			c.SessionID, c.OrganizationID, c.UserID, c.SessionID, c.OrganizationID, c.UserID).Error; err != nil {
			return err
		}
		res = tx.Exec(`UPDATE insights_summary_claims SET owner_token = NULL, lease_until = NULL, claimed_at = NULL, claim_deadline = NULL,
 attempts = 0, next_attempt_at = clock_timestamp() WHERE `+claimPredicate, claimArgs(c)...)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return insightsummary.ErrClaimLost
		}
		return nil
	})
	if errors.Is(err, insightsummary.ErrClaimLost) || errors.Is(err, insightsummary.ErrInvalidClaim) {
		return err
	}
	if err != nil {
		return repoError(ctx, err)
	}
	return nil
}
