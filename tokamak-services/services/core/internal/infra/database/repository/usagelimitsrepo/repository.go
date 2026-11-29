package usagelimitsrepo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/transaction"
)

type Repository struct {
	db *transaction.Database
}

var _ usagelimits.Repository = (*Repository)(nil)

// NewRepository binds the repository to the TRANSACTION-AWARE database handle.
//
// It used to hold a raw *gorm.DB, which meant every method opened its own
// transaction and could not join a caller's. That is fine on its own, and it was
// how this repository worked for its whole life — but it makes ADR-0002 AT-6
// unachievable: "CREATED and LIMIT_RESERVED are committed by the SAME opening
// transaction". With a raw handle, the billing admission coordinator's attempt
// insert and this repository's reservation commit separately, so a crash between
// them leaves either a reservation nobody will release or an attempt with no
// reservation to release.
//
// Behaviour outside a transaction is unchanged: Database.GetTx returns the base
// handle when the context carries no transaction, so every existing caller sees
// exactly what it saw before.
func NewRepository(db *transaction.Database) usagelimits.Repository {
	return &Repository{db: db}
}

// conn returns the ambient transaction when there is one, and the base handle
// otherwise.
//
// Where a method already wraps its work in .Transaction(...), calling it on an
// ambient transaction makes GORM open a SAVEPOINT rather than a second
// transaction — so the method keeps its own atomicity while still committing
// with the caller's work.
func (r *Repository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx)
}

func (r *Repository) ListPolicies(ctx context.Context) ([]usagelimits.Policy, error) {
	var policies []usagelimits.Policy
	err := r.conn(ctx).WithContext(ctx).
		Order("scope_kind ASC, scope_id ASC NULLS FIRST, id ASC").
		Find(&policies).Error
	return policies, err
}

func (r *Repository) CreatePolicy(ctx context.Context, policy *usagelimits.Policy) (*usagelimits.Policy, error) {
	if policy == nil {
		return nil, errors.New("policy is required")
	}
	normalizePolicy(policy)
	if err := validatePolicy(*policy); err != nil {
		return nil, err
	}
	err := r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := resolveModelSetTx(tx, policy); err != nil {
			return err
		}
		if err := r.validateHierarchyTx(tx, *policy); err != nil {
			return err
		}
		return tx.Create(policy).Error
	})
	if err != nil {
		return nil, err
	}
	return policy, nil
}

// UpdatePolicy applies the patch and hierarchy-validates the merged result
// inside one transaction with the policy row locked, so concurrent patches
// serialize (no lost updates) and the validated snapshot is exactly the one
// persisted.
func (r *Repository) UpdatePolicy(ctx context.Context, id int64, patch usagelimits.PolicyPatch) (*usagelimits.Policy, error) {
	var policy usagelimits.Policy
	err := r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&policy, id).Error; err != nil {
			// Map the target-row lookup specifically — a record-not-found
			// surfacing from any later step must not masquerade as a 404.
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return usagelimits.ErrPolicyNotFound
			}
			return err
		}
		usagelimits.ApplyPatch(&policy, patch)
		normalizePolicy(&policy)
		if err := validatePolicy(policy); err != nil {
			return err
		}
		// Only a patch that names the model set re-validates it against the
		// catalog: a model retired after the budget was written must not make
		// every later edit of the amount fail.
		if patch.ModelIDs != nil || patch.ModelPatterns != nil {
			if err := resolveModelSetTx(tx, &policy); err != nil {
				return err
			}
		}
		if err := r.validateHierarchyTx(tx, policy); err != nil {
			return err
		}
		return tx.Save(&policy).Error
	})
	if err != nil {
		return nil, err
	}
	return &policy, nil
}

// validateHierarchyTx blocks a child policy whose limits exceed a comparable
// ancestor's, evaluated within the caller's transaction. Disabled policies
// may stage any value; the check re-runs on the merged result when they are
// enabled. Note an ancestor that is disabled, then re-enabled with a tighter
// limit, does not retro-block its children — they surface as
// children_exceeding warnings on the re-enable write, and runtime min-wins
// already enforces the tighter ancestor.
func (r *Repository) validateHierarchyTx(tx *gorm.DB, policy usagelimits.Policy) error {
	// An agent has no membership row; the service checks it against auth's
	// directory before the write (Service.verifyAgentTarget).
	if policy.OrganizationID != nil && policy.ScopeKind != usagelimits.ScopeAgent {
		var count int64
		table, idColumn := "organization_members", "user_id"
		if policy.ScopeKind == usagelimits.ScopeTeam {
			table, idColumn = "teams", "id"
		}
		q := tx.Table(table).Where(idColumn+" = ? AND organization_id = ?", *policy.ScopeID, *policy.OrganizationID)
		if policy.ScopeKind == usagelimits.ScopeTeam {
			q = q.Where("archived_at IS NULL")
		}
		if err := q.Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return usagelimits.NewValidationError("budget target does not belong to the organization")
		}
	}
	if !policy.Enabled {
		return nil
	}
	var anchor []uint
	if policy.OrganizationID != nil {
		anchor = append(anchor, *policy.OrganizationID)
	}
	ancestors, err := r.policiesForHierarchy(tx, policy.ScopeKind, policy.ScopeID, false, anchor...)
	if err != nil {
		return err
	}
	if violations := usagelimits.ValidateAgainstAncestors(policy, ancestors); len(violations) > 0 {
		return &usagelimits.ClampError{Violations: violations}
	}
	return nil
}

func (r *Repository) DeletePolicy(ctx context.Context, id int64) error {
	return r.conn(ctx).WithContext(ctx).Delete(&usagelimits.Policy{}, id).Error
}

func (r *Repository) GetPolicy(ctx context.Context, id int64) (*usagelimits.Policy, error) {
	var policy usagelimits.Policy
	if err := r.conn(ctx).WithContext(ctx).First(&policy, id).Error; err != nil {
		return nil, err
	}
	return &policy, nil
}

func (r *Repository) PoliciesForHierarchy(ctx context.Context, kind usagelimits.ScopeKind, scopeID *uint, includeSelf bool, organizationID ...uint) ([]usagelimits.Policy, error) {
	return r.policiesForHierarchy(r.conn(ctx).WithContext(ctx), kind, scopeID, includeSelf, organizationID...)
}

func (r *Repository) policiesForHierarchy(db *gorm.DB, kind usagelimits.ScopeKind, scopeID *uint, includeSelf bool, organizationID ...uint) ([]usagelimits.Policy, error) {
	clauses := []string{}
	args := []any{}
	addScope := func(scopeKind usagelimits.ScopeKind, id *uint) {
		if scopeKind == usagelimits.ScopePlatform {
			clauses = append(clauses, "scope_kind = ?")
			args = append(args, usagelimits.ScopePlatform)
			return
		}
		if id == nil || *id == 0 {
			return
		}
		clauses = append(clauses, "scope_kind = ? AND scope_id = ?")
		args = append(args, scopeKind, *id)
	}

	if kind != usagelimits.ScopePlatform {
		addScope(usagelimits.ScopePlatform, nil)
	}
	switch kind {
	case usagelimits.ScopeTeam:
		if scopeID != nil {
			var orgID uint
			if err := db.Table("teams").Where("id = ?", *scopeID).Pluck("organization_id", &orgID).Error; err != nil {
				return nil, err
			}
			addScope(usagelimits.ScopeOrganization, &orgID)
		}
	case usagelimits.ScopeAgent:
		// The agent's other budgets are its nearest ancestors (an agent cap
		// over a tier pool over a per-user allowance); IsComparableAncestor
		// skips the policy itself and its siblings.
		if len(organizationID) > 0 {
			addScope(usagelimits.ScopeOrganization, &organizationID[0])
			if scopeID != nil && *scopeID != 0 {
				clauses = append(clauses, "scope_kind = ? AND scope_id = ? AND organization_id = ?")
				args = append(args, usagelimits.ScopeAgent, *scopeID, organizationID[0])
			}
		}
		includeSelf = false
	case usagelimits.ScopeUser:
		if len(organizationID) > 0 {
			addScope(usagelimits.ScopeOrganization, &organizationID[0])
			break
		}
		// A user may belong to several organizations and any of them can
		// constrain the user at runtime (org policies apply per request),
		// so user-scope policies clamp against EVERY org the user is in —
		// not just the single-org heuristic used for subject resolution.
		if scopeID != nil {
			orgIDs, err := r.resolveUserOrganizations(db, *scopeID)
			if err != nil {
				return nil, err
			}
			if len(orgIDs) > 0 {
				clauses = append(clauses, "scope_kind = ? AND scope_id IN ?")
				args = append(args, usagelimits.ScopeOrganization, orgIDs)
			}
		}
	default:
		// platform and organization policies have no comparable ancestor scope
	}
	if includeSelf {
		if kind == usagelimits.ScopeUser && scopeID != nil && len(organizationID) > 0 {
			clauses = append(clauses, "scope_kind = ? AND scope_id = ? AND (organization_id IS NULL OR organization_id = ?)")
			args = append(args, kind, *scopeID, organizationID[0])
		} else {
			addScope(kind, scopeID)
		}
	}
	if len(clauses) == 0 {
		return nil, nil
	}

	var policies []usagelimits.Policy
	err := db.
		Where("enabled = ?", true).
		Where("("+strings.Join(clauses, ") OR (")+")", args...).
		Order("scope_kind ASC, id ASC").
		Find(&policies).Error
	return policies, err
}

func (r *Repository) resolveUserOrganizations(db *gorm.DB, userID uint) ([]uint, error) {
	var orgIDs []uint
	err := db.
		Table("organization_members").
		Where("user_id = ?", userID).
		Pluck("organization_id", &orgIDs).Error
	return orgIDs, err
}

// maxDescendantPolicies bounds the descendant scan that powers the
// warn-only children_exceeding response; warnings past the cap are dropped,
// never the enforcement (runtime min-wins is unaffected).
const maxDescendantPolicies = 500

func (r *Repository) DescendantPolicies(ctx context.Context, parent usagelimits.Policy) ([]usagelimits.Policy, error) {
	q := r.conn(ctx).WithContext(ctx).Where("enabled = ?", true)
	switch parent.ScopeKind {
	case usagelimits.ScopePlatform:
		q = q.Where("scope_kind <> ?", usagelimits.ScopePlatform)
	case usagelimits.ScopeOrganization:
		if parent.ScopeID == nil || *parent.ScopeID == 0 {
			return nil, nil
		}
		q = q.Where(
			"(scope_kind IN ? AND organization_id = ?) OR (scope_kind = ? AND organization_id IS NULL AND scope_id IN (SELECT user_id FROM organization_members WHERE organization_id = ?))",
			[]usagelimits.ScopeKind{usagelimits.ScopeUser, usagelimits.ScopeTeam, usagelimits.ScopeAgent}, *parent.ScopeID,
			usagelimits.ScopeUser, *parent.ScopeID,
		)
	case usagelimits.ScopeAgent:
		if parent.ScopeID == nil || parent.OrganizationID == nil {
			return nil, nil
		}
		q = q.Where("scope_kind = ? AND scope_id = ? AND organization_id = ? AND id <> ?",
			usagelimits.ScopeAgent, *parent.ScopeID, *parent.OrganizationID, parent.ID)
	default:
		return nil, nil
	}
	var policies []usagelimits.Policy
	err := q.Order("scope_kind ASC, id ASC").Limit(maxDescendantPolicies).Find(&policies).Error
	return policies, err
}

func (r *Repository) ListPoliciesForOrg(ctx context.Context, orgID uint) ([]usagelimits.Policy, error) {
	var policies []usagelimits.Policy
	err := r.conn(ctx).WithContext(ctx).
		Where(
			"(scope_kind = ? AND scope_id = ?) OR (scope_kind IN ? AND organization_id = ?)",
			usagelimits.ScopeOrganization, orgID,
			[]usagelimits.ScopeKind{usagelimits.ScopeUser, usagelimits.ScopeTeam, usagelimits.ScopeAgent}, orgID,
		).
		Order("scope_kind ASC, scope_id ASC NULLS FIRST, id ASC").
		Find(&policies).Error
	return policies, err
}

func (r *Repository) TeamInOrg(ctx context.Context, teamID, orgID uint) (bool, error) {
	var count int64
	err := r.conn(ctx).WithContext(ctx).Table("teams").Where("id = ? AND organization_id = ?", teamID, orgID).Count(&count).Error
	return count > 0, err
}

func (r *Repository) UserInOrg(ctx context.Context, userID, orgID uint) (bool, error) {
	var count int64
	err := r.conn(ctx).WithContext(ctx).
		Table("organization_members").
		Where("user_id = ? AND organization_id = ?", userID, orgID).
		Count(&count).Error
	return count > 0, err
}

func (r *Repository) GetWindow(ctx context.Context, id int64) (*usagelimits.Window, error) {
	var window usagelimits.Window
	err := r.conn(ctx).WithContext(ctx).First(&window, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &window, nil
}

// ResetWindow ends a window now and releases its reservations. For a rolling
// policy one bucket is not a meaningful unit to an administrator — the budget's
// "used" is the sum over the range — so resetting any bucket resets every
// active bucket of the same policy and subject.
func (r *Repository) ResetWindow(ctx context.Context, id int64, now time.Time, adjustment *usagelimits.WindowAdjustment) (*usagelimits.Window, error) {
	var window usagelimits.Window
	err := r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&window, id).Error; err != nil {
			return err
		}
		ids := []int64{window.ID}
		var policy usagelimits.Policy
		if err := tx.First(&policy, window.PolicyID).Error; err != nil {
			return err
		}
		if usagelimits.NormalizedWindowKind(policy.WindowKind) == usagelimits.WindowRolling {
			if err := tx.Model(&usagelimits.Window{}).
				Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("policy_id = ? AND subject_key = ? AND status = ?", window.PolicyID, window.SubjectKey, "active").
				Pluck("id", &ids).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&usagelimits.Window{}).Where("id IN ?", ids).Updates(map[string]any{
			"status":                "reset",
			"window_end":            gorm.Expr("LEAST(window_end, ?)", now),
			"reserved_requests":     0,
			"reserved_total_tokens": 0,
			"reserved_cost_usd":     decimal.Zero,
			"updated_at":            now,
		}).Error; err != nil {
			return err
		}
		if err := tx.First(&window, id).Error; err != nil {
			return err
		}
		if adjustment != nil {
			adjustment.PolicyID, adjustment.WindowID, adjustment.SubjectKey = window.PolicyID, window.ID, window.SubjectKey
			adjustment.CreatedAt = now
			if err := tx.Create(adjustment).Error; err != nil {
				return err
			}
		}
		return tx.Model(&usagelimits.Reservation{}).
			Where("window_id IN ? AND status = ?", ids, usagelimits.ReservationReserved).
			Updates(map[string]any{
				"status":      usagelimits.ReservationCanceled,
				"canceled_at": now,
			}).Error
	})
	if err != nil {
		return nil, err
	}
	return &window, nil
}

func (r *Repository) ResolveSingleOrganizationForUser(ctx context.Context, userID uint) (*uint, error) {
	var rows []struct {
		OrganizationID uint
	}
	err := r.conn(ctx).WithContext(ctx).
		Table("organization_members").
		Select("organization_id").
		Where("user_id = ?", userID).
		Limit(2).
		Scan(&rows).Error
	if err != nil || len(rows) != 1 {
		return nil, err
	}
	return &rows[0].OrganizationID, nil
}

func (r *Repository) CheckAndReserve(ctx context.Context, req usagelimits.CheckRequest) (*usagelimits.CheckResult, error) {
	result := &usagelimits.CheckResult{Allowed: true}
	req.Amount = req.Amount.Normalize()

	policies, err := r.matchingPolicies(ctx, req.Subject, req.Match, req.Now)
	if err != nil || len(policies) == 0 {
		return result, err
	}
	policies, refusal := placeTagged(policies, req.Subject)
	if refusal != nil {
		result.Allowed = false
		result.TagRefusal = refusal
		return result, &usagelimits.LimitExceededError{Result: result}
	}
	if len(policies) == 0 {
		return result, nil
	}

	groupID := uuid.NewString()
	var limitErr *usagelimits.LimitExceededError
	err = r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		decisions := make([]usagelimits.PolicyDecision, 0, len(policies))
		violations := make([]usagelimits.PolicyDecision, 0)

		for _, policy := range policies {
			subjectKey := usagelimits.SubjectKey(policy, req.Subject)
			window, err := r.currentOrCreateWindow(tx, policy, subjectKey, req.Now)
			if err != nil {
				return err
			}
			decision, err := decide(tx, policy, *window, subjectKey, req.Amount, req.Now)
			if err != nil {
				return err
			}
			decisions = append(decisions, decision)
			if decision.WouldExceed && policy.EnforcementMode == usagelimits.EnforcementBlock {
				violations = append(violations, decision)
			}
		}

		if len(violations) > 0 {
			result.Allowed = false
			result.Decisions = decisions
			result.Violations = violations
			result.ResetAt = earliestReset(violations)
			if result.ResetAt != nil {
				result.RetryAfterSeconds = maxInt64(1, int64(result.ResetAt.Sub(req.Now).Seconds()))
			}
			limitErr = &usagelimits.LimitExceededError{Result: result}
			return limitErr
		}

		for _, decision := range decisions {
			if err := reserveWindow(tx, decision.Window.ID, req.Amount); err != nil {
				return err
			}
			if err := tx.Create(&usagelimits.Reservation{
				GroupID:              groupID,
				PolicyID:             decision.Policy.ID,
				WindowID:             decision.Window.ID,
				Status:               usagelimits.ReservationReserved,
				EstimatedRequests:    req.Amount.Requests,
				EstimatedTotalTokens: req.Amount.TotalTokens,
				EstimatedCostUSD:     req.Amount.CostUSD,
			}).Error; err != nil {
				return err
			}
		}

		result.Allowed = true
		result.ReservationGroupID = &groupID
		result.Decisions = decisions
		return nil
	})
	if limitErr != nil {
		return result, limitErr
	}
	return result, err
}

func (r *Repository) CurrentStatus(ctx context.Context, req usagelimits.CheckRequest) (*usagelimits.CheckResult, error) {
	result := &usagelimits.CheckResult{Allowed: true}
	req.Amount = req.Amount.Normalize()
	policies, err := r.matchingPolicies(ctx, req.Subject, req.Match, req.Now)
	if err != nil {
		return nil, err
	}
	policies, _ = placeTagged(policies, req.Subject)
	db := r.conn(ctx).WithContext(ctx)
	for _, policy := range policies {
		subjectKey := usagelimits.SubjectKey(policy, req.Subject)
		window, err := r.currentWindow(ctx, policy, subjectKey, req.Now)
		if err != nil {
			return nil, err
		}
		if window == nil {
			start, end := usagelimits.PeriodBounds(policy, req.Now)
			window = &usagelimits.Window{
				PolicyID:    policy.ID,
				SubjectKey:  subjectKey,
				WindowStart: start,
				WindowEnd:   end,
				Status:      "not_started",
			}
		}
		decision, err := decide(db, policy, *window, subjectKey, req.Amount, req.Now)
		if err != nil {
			return nil, err
		}
		result.Decisions = append(result.Decisions, decision)
		if decision.WouldExceed {
			result.Violations = append(result.Violations, decision)
		}
	}
	return result, nil
}

func (r *Repository) FinalizeReservationGroup(ctx context.Context, groupID string, actual usagelimits.Amount) error {
	actual = actual.Normalize()
	return r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var reservations []usagelimits.Reservation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("group_id = ? AND status = ?", groupID, usagelimits.ReservationReserved).
			Find(&reservations).Error; err != nil {
			return err
		}
		now := time.Now()
		for _, reservation := range reservations {
			if err := tx.Model(&usagelimits.Window{}).
				Where("id = ?", reservation.WindowID).
				Updates(map[string]any{
					"reserved_requests":     gorm.Expr("GREATEST(reserved_requests - ?, 0)", reservation.EstimatedRequests),
					"reserved_total_tokens": gorm.Expr("GREATEST(reserved_total_tokens - ?, 0)", reservation.EstimatedTotalTokens),
					"reserved_cost_usd":     gorm.Expr("GREATEST(reserved_cost_usd - ?, 0)", reservation.EstimatedCostUSD),
					"used_requests":         gorm.Expr("used_requests + ?", actual.Requests),
					"used_total_tokens":     gorm.Expr("used_total_tokens + ?", actual.TotalTokens),
					"used_cost_usd":         gorm.Expr("used_cost_usd + ?", actual.CostUSD),
					"updated_at":            now,
				}).Error; err != nil {
				return err
			}
			if err := tx.Model(&usagelimits.Reservation{}).
				Where("id = ?", reservation.ID).
				Updates(map[string]any{
					"status":              usagelimits.ReservationFinalized,
					"actual_requests":     actual.Requests,
					"actual_total_tokens": actual.TotalTokens,
					"actual_cost_usd":     actual.CostUSD,
					"finalized_at":        now,
				}).Error; err != nil {
				return err
			}
		}
		// Threshold alerts are decided on settled usage, in the settlement's own
		// transaction: the event and its outbox row exist exactly when the usage
		// that crossed the threshold does. They run in a savepoint, and a failure
		// there is logged, never returned: an alert must not be able to roll back
		// a settlement, which on billed deployments carries money.
		if err := tx.Transaction(func(sp *gorm.DB) error {
			return emitThresholdEventsTx(sp, reservations, actual, now)
		}); err != nil {
			log.Error().Err(err).Str("reservation_group", groupID).Msg("[usage-limits] budget threshold alert not recorded; settlement kept")
		}
		return nil
	})
}

func (r *Repository) CancelReservationGroup(ctx context.Context, groupID string) error {
	return r.conn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var reservations []usagelimits.Reservation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("group_id = ? AND status = ?", groupID, usagelimits.ReservationReserved).
			Find(&reservations).Error; err != nil {
			return err
		}
		now := time.Now()
		for _, reservation := range reservations {
			if err := tx.Model(&usagelimits.Window{}).
				Where("id = ?", reservation.WindowID).
				Updates(map[string]any{
					"reserved_requests":     gorm.Expr("GREATEST(reserved_requests - ?, 0)", reservation.EstimatedRequests),
					"reserved_total_tokens": gorm.Expr("GREATEST(reserved_total_tokens - ?, 0)", reservation.EstimatedTotalTokens),
					"reserved_cost_usd":     gorm.Expr("GREATEST(reserved_cost_usd - ?, 0)", reservation.EstimatedCostUSD),
					"updated_at":            now,
				}).Error; err != nil {
				return err
			}
			if err := tx.Model(&usagelimits.Reservation{}).
				Where("id = ?", reservation.ID).
				Updates(map[string]any{
					"status":      usagelimits.ReservationCanceled,
					"canceled_at": now,
				}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Repository) matchingPolicies(ctx context.Context, subject usagelimits.Subject, match usagelimits.Match, now time.Time) ([]usagelimits.Policy, error) {
	clauses := []string{"scope_kind = ?"}
	args := []any{usagelimits.ScopePlatform}
	if subject.OrganizationID != nil {
		clauses = append(clauses, "scope_kind = ? AND scope_id = ?")
		args = append(args, usagelimits.ScopeOrganization, *subject.OrganizationID)
	}
	if subject.TeamID != nil && subject.OrganizationID != nil {
		clauses = append(clauses, "scope_kind = ? AND scope_id = ? AND organization_id = ?")
		args = append(args, usagelimits.ScopeTeam, *subject.TeamID, *subject.OrganizationID)
	}
	clauses = append(clauses, "scope_kind = ? AND scope_id = ? AND (organization_id IS NULL OR organization_id = ?)")
	args = append(args, usagelimits.ScopeUser, subject.UserID, subject.OrganizationID)
	// An agent's budgets bind only requests on that agent's key, in the
	// organization the key belongs to, and only when the request carries
	// every tag the budget requires (tags.go).
	if subject.Agent && subject.OrganizationID != nil {
		clauses = append(clauses, "scope_kind = ? AND scope_id = ? AND organization_id = ? AND tag_match <@ ?::text[]")
		args = append(args, usagelimits.ScopeAgent, subject.UserID, *subject.OrganizationID, pq.StringArray(nonNilTags(subject.Tags)))
	}

	q := r.conn(ctx).WithContext(ctx).
		Where("enabled = ?", true).
		Where("("+strings.Join(clauses, ") OR (")+")", args...)
	if !match.AllTraffic {
		q = addOptionalMatch(q, "provider", match.Provider)
		q = addModelMatch(q, match.Model)
		q = addOptionalMatch(q, "source", match.Source)
		if match.OrgKey {
			q = q.Where("NOT exclude_org_key")
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	// A date-range budget is inert outside its range: it neither blocks nor
	// counts a request there.
	q = q.Where("(window_kind <> ? OR (starts_at <= ? AND ends_at > ?))", usagelimits.WindowDateRange, now, now)

	var policies []usagelimits.Policy
	err := q.Order("scope_kind ASC, id ASC").Find(&policies).Error
	return policies, err
}

// addModelMatch admits a policy for the request's model. A policy with a
// model set matches when the model is one of its ids or starts with
// one of its patterns' prefixes; a policy without one keeps the legacy
// optional equality on the free-text model column. The request's model is the
// catalog public id — handlers canonicalise aliases before admission.
func addModelMatch(q *gorm.DB, model string) *gorm.DB {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return q.Where("cardinality(model_ids) = 0 AND cardinality(model_patterns) = 0 AND model IS NULL")
	}
	return q.Where(`((cardinality(model_ids) = 0 AND cardinality(model_patterns) = 0 AND (model IS NULL OR LOWER(model) = ?))
		OR ? = ANY(model_ids)
		OR EXISTS (SELECT 1 FROM unnest(model_patterns) AS pattern WHERE starts_with(?, rtrim(pattern, '*'))))`, model, model, model)
}

// placeTagged applies the per-tag rule to the matched policies. A blocking
// per_tag budget that cannot place the request refuses it; a track-only one
// never refuses, so it simply does not count a request it cannot place.
func placeTagged(policies []usagelimits.Policy, subject usagelimits.Subject) ([]usagelimits.Policy, *usagelimits.TagRefusal) {
	kept := policies[:0:0]
	for _, policy := range policies {
		if policy.Allocation == usagelimits.AllocationPerTag {
			if refusal := usagelimits.CheckTagValues([]usagelimits.Policy{policy}, subject); refusal != nil {
				if policy.EnforcementMode == usagelimits.EnforcementBlock {
					return nil, refusal
				}
				continue
			}
		}
		kept = append(kept, policy)
	}
	return kept, nil
}

func nonNilTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

func addOptionalMatch(q *gorm.DB, column string, value string) *gorm.DB {
	value = strings.TrimSpace(value)
	if value == "" {
		return q.Where(column + " IS NULL")
	}
	return q.Where("("+column+" IS NULL OR LOWER("+column+") = LOWER(?))", value)
}

// lockWindowSubject serialises everything that reads and then writes one
// policy's window for one subject: admission and an administrator extension.
func lockWindowSubject(tx *gorm.DB, policy usagelimits.Policy, subjectKey string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", fmt.Sprintf("usage-limit:%d:%s", policy.ID, subjectKey)).Error
}

func (r *Repository) currentOrCreateWindow(tx *gorm.DB, policy usagelimits.Policy, subjectKey string, now time.Time) (*usagelimits.Window, error) {
	if err := lockWindowSubject(tx, policy, subjectKey); err != nil {
		return nil, err
	}
	if window, err := r.currentWindowTx(tx, policy, subjectKey, now, true); err == nil && window != nil {
		return window, nil
	} else if err != nil {
		return nil, err
	}
	start, end := usagelimits.PeriodBounds(policy, now)
	window := &usagelimits.Window{
		PolicyID:    policy.ID,
		SubjectKey:  subjectKey,
		WindowStart: start,
		WindowEnd:   end,
		Status:      "active",
	}
	if err := tx.Create(window).Error; err != nil {
		return nil, err
	}
	return window, nil
}

func (r *Repository) currentWindow(ctx context.Context, policy usagelimits.Policy, subjectKey string, now time.Time) (*usagelimits.Window, error) {
	return r.currentWindowTx(r.conn(ctx).WithContext(ctx), policy, subjectKey, now, false)
}

func (r *Repository) currentWindowTx(tx *gorm.DB, policy usagelimits.Policy, subjectKey string, now time.Time, lock bool) (*usagelimits.Window, error) {
	var window usagelimits.Window
	q := tx.Where("policy_id = ? AND subject_key = ? AND status = ? AND window_start <= ? AND window_end > ?", policy.ID, subjectKey, "active", now, now).
		Order("window_start DESC")
	if lock {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	err := q.First(&window).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &window, nil
}

func reserveWindow(tx *gorm.DB, windowID int64, amount usagelimits.Amount) error {
	return tx.Model(&usagelimits.Window{}).
		Where("id = ?", windowID).
		Updates(map[string]any{
			"reserved_requests":     gorm.Expr("reserved_requests + ?", amount.Requests),
			"reserved_total_tokens": gorm.Expr("reserved_total_tokens + ?", amount.TotalTokens),
			"reserved_cost_usd":     gorm.Expr("reserved_cost_usd + ?", amount.CostUSD),
			"updated_at":            time.Now(),
		}).Error
}

// decide builds the policy's decision for one request. For a rolling policy
// window is today's bucket — the row a reservation lands on — while used and
// reserved are the sums over every bucket in the trailing range.
func decide(db *gorm.DB, policy usagelimits.Policy, window usagelimits.Window, subjectKey string, amount usagelimits.Amount, now time.Time) (usagelimits.PolicyDecision, error) {
	if usagelimits.NormalizedWindowKind(policy.WindowKind) != usagelimits.WindowRolling {
		// An administrator's extension raises this window's USD limit only.
		policy = usagelimits.WithWindowExtra(policy, window)
		decision := buildDecision(policy, window, subjectKey, windowUsed(window), windowReserved(window), amount)
		decision.PeriodStart, decision.PeriodEnd = window.WindowStart, window.WindowEnd
		return decision, nil
	}
	buckets, err := rollingBuckets(db, policy, subjectKey, now)
	if err != nil {
		return usagelimits.PolicyDecision{}, err
	}
	summary := usagelimits.SummarizeRolling(policy, buckets, now)
	decision := buildDecision(policy, window, subjectKey, summary.Used, summary.Reserved, amount)
	decision.PeriodStart, decision.PeriodEnd = summary.PeriodStart, summary.PeriodEnd
	decision.NextReleaseUSD = summary.NextReleaseUSD
	return decision, nil
}

// rollingBuckets returns the policy's active buckets for subjectKey inside the
// trailing range at now. Callers hold the window's advisory lock when they are
// about to reserve, so the sum cannot move under them.
func rollingBuckets(db *gorm.DB, policy usagelimits.Policy, subjectKey string, now time.Time) ([]usagelimits.Window, error) {
	var buckets []usagelimits.Window
	err := db.Where("policy_id = ? AND subject_key = ? AND status = ? AND window_start >= ? AND window_start <= ?",
		policy.ID, subjectKey, "active", usagelimits.RollingRangeStart(policy, now), now).
		Order("window_start ASC").
		Find(&buckets).Error
	return buckets, err
}

func windowUsed(window usagelimits.Window) usagelimits.Amount {
	return usagelimits.Amount{Requests: window.UsedRequests, TotalTokens: window.UsedTotalTokens, CostUSD: window.UsedCostUSD}
}

func windowReserved(window usagelimits.Window) usagelimits.Amount {
	return usagelimits.Amount{Requests: window.ReservedRequests, TotalTokens: window.ReservedTotalTokens, CostUSD: window.ReservedCostUSD}
}

func buildDecision(policy usagelimits.Policy, window usagelimits.Window, subjectKey string, used, reserved, amount usagelimits.Amount) usagelimits.PolicyDecision {
	limit := usagelimits.AmountLimitView{
		Requests:    cloneInt64Ptr(policy.LimitRequests),
		TotalTokens: cloneInt64Ptr(policy.LimitTotalTokens),
		CostUSD:     cloneDecimalPtr(policy.LimitUSD),
	}
	remaining := remainingAmount(policy, used, reserved)
	wouldExceed := policy.LimitRequests != nil && used.Requests+reserved.Requests+amount.Requests > *policy.LimitRequests
	if policy.LimitTotalTokens != nil && used.TotalTokens+reserved.TotalTokens+amount.TotalTokens > *policy.LimitTotalTokens {
		wouldExceed = true
	}
	if policy.LimitUSD != nil && used.CostUSD.Add(reserved.CostUSD).Add(amount.CostUSD).GreaterThan(*policy.LimitUSD) {
		wouldExceed = true
	}
	return usagelimits.PolicyDecision{
		Policy:      policy,
		Window:      window,
		SubjectKey:  subjectKey,
		WouldExceed: wouldExceed,
		Remaining:   remaining,
		Used:        used,
		Reserved:    reserved,
		Limit:       limit,
	}
}

func remainingAmount(policy usagelimits.Policy, used, reserved usagelimits.Amount) usagelimits.Amount {
	remaining := usagelimits.Amount{CostUSD: decimal.Zero}
	if policy.LimitRequests != nil {
		remaining.Requests = maxInt64(0, *policy.LimitRequests-used.Requests-reserved.Requests)
	}
	if policy.LimitTotalTokens != nil {
		remaining.TotalTokens = maxInt64(0, *policy.LimitTotalTokens-used.TotalTokens-reserved.TotalTokens)
	}
	if policy.LimitUSD != nil {
		remaining.CostUSD = policy.LimitUSD.Sub(used.CostUSD).Sub(reserved.CostUSD)
		if remaining.CostUSD.IsNegative() {
			remaining.CostUSD = decimal.Zero
		}
	}
	return remaining
}

func earliestReset(violations []usagelimits.PolicyDecision) *time.Time {
	var out *time.Time
	for _, violation := range violations {
		t := violation.PeriodEnd
		if t.IsZero() {
			t = violation.Window.WindowEnd
		}
		if out == nil || t.Before(*out) {
			out = &t
		}
	}
	return out
}

func normalizePolicy(policy *usagelimits.Policy) {
	policy.WindowKind = usagelimits.NormalizedWindowKind(policy.WindowKind)
	if policy.WindowSeconds <= 0 {
		policy.WindowSeconds = usagelimits.DefaultWindowSeconds
	}
	if policy.Allocation == "" {
		policy.Allocation = usagelimits.AllocationShared
	}
	if policy.EnforcementMode == "" {
		policy.EnforcementMode = usagelimits.EnforcementObserve
	}
	policy.Provider = usagelimits.NormalizeStringPtr(policy.Provider)
	policy.Model = usagelimits.NormalizeStringPtr(policy.Model)
	policy.Source = usagelimits.NormalizeStringPtr(policy.Source)
	policy.Description = usagelimits.NormalizeStringPtr(policy.Description)
	policy.Name = usagelimits.NormalizeStringPtr(policy.Name)
	policy.TimeZone = strings.TrimSpace(policy.TimeZone)
	if policy.TimeZone == "" {
		policy.TimeZone = usagelimits.DefaultTimeZone
	}
	usagelimits.NormalizeModelSet(policy)
	policy.TagMatch = usagelimits.NormalizeTagMatch(policy.TagMatch)
	policy.TagKey = usagelimits.NormalizeTagKey(policy.TagKey)
	if policy.AlertThresholds != nil {
		policy.AlertThresholds = usagelimits.NormalizeAlertThresholds(policy.AlertThresholds)
	}
}

// validatePolicy delegates to the domain rules; kept as a local alias so
// every persistence path keeps validating the exact snapshot it writes.
func validatePolicy(policy usagelimits.Policy) error {
	return usagelimits.ValidatePolicy(policy)
}

func cloneInt64Ptr(in *int64) *int64 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func cloneDecimalPtr(in *decimal.Decimal) *decimal.Decimal {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
