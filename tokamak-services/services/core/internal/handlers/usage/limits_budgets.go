package usage

import (
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/responses"
)

// Budgets v2 reads: a budget's alert log and spend
// breakdown for its administrators, and "your budgets" for a member.

// orgPolicy loads a policy the active organization manages, answering 404 for
// one it does not — the same answer as a missing policy, so ids of another
// tenant's budgets are not probeable.
func (h *UsageHandler) orgPolicy(c *gin.Context) (*usagelimits.Policy, bool) {
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return nil, false
	}
	id, ok := parseInt64Path(c, "policyId")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "policyId is required"})
		return nil, false
	}
	policy, err := h.limitService.GetPolicy(c.Request.Context(), id)
	if err != nil || policy == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "policy not found"})
		return nil, false
	}
	inScope, err := h.policyInOrg(c.Request.Context(), *policy, orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to verify policy scope"})
		return nil, false
	}
	if !inScope {
		c.JSON(http.StatusNotFound, gin.H{"error": "policy not found"})
		return nil, false
	}
	return policy, true
}

// ListOrgBudgetEvents is a budget's threshold events with each delivery
// attempt: the notification delivery log.
func (h *UsageHandler) ListOrgBudgetEvents(c *gin.Context) {
	policy, ok := h.orgPolicy(c)
	if !ok {
		return
	}
	events, err := h.budgetAlerts.ListEvents(c.Request.Context(), policy.ID)
	if err != nil {
		responses.HandleError(c, err, "failed to load budget events")
		return
	}
	if events == nil {
		events = []budgetalerts.EventView{}
	}
	c.JSON(http.StatusOK, gin.H{"events": events, "email_configured": h.budgetAlerts.EmailConfigured()})
}

// GetOrgBudgetBreakdown is a budget's current-period spend by member and
// model. Per-member figures are for budget administrators only (D4).
func (h *UsageHandler) GetOrgBudgetBreakdown(c *gin.Context) {
	policy, ok := h.orgPolicy(c)
	if !ok {
		return
	}
	breakdown, err := h.limitService.Breakdown(c.Request.Context(), *policy, time.Now())
	if err != nil {
		responses.HandleError(c, err, "failed to load budget spend")
		return
	}
	c.JSON(http.StatusOK, breakdown)
}

// myBudget is one budget as the member it applies to sees it: the totals, the
// caller's own spend in it, and never another member's.
type myBudget struct {
	Policy usagelimits.Policy `json:"policy"`
	// AppliesVia says why it applies: "organization" (every request in the
	// organization), "team" (requests from a key attributed to Team), or
	// "member" (the caller's own budget).
	AppliesVia     string                      `json:"applies_via"`
	Team           *myBudgetTeam               `json:"team,omitempty"`
	SubjectKey     string                      `json:"subject_key"`
	Used           usagelimits.Amount          `json:"used"`
	Reserved       usagelimits.Amount          `json:"reserved"`
	Remaining      usagelimits.Amount          `json:"remaining"`
	Limit          usagelimits.AmountLimitView `json:"limit"`
	PeriodStart    time.Time                   `json:"period_start"`
	PeriodEnd      time.Time                   `json:"period_end"`
	NextReleaseUSD *decimal.Decimal            `json:"next_release_usd,omitempty"`
	YourSpendUSD   decimal.Decimal             `json:"your_spend_usd"`
}

type myBudgetTeam struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

// GetMyBudgets lists every budget that applies to the caller's requests in an
// organization: its caps, each team they belong to (a team budget binds the
// requests of keys attributed to that team), and their own. It explains; it
// never nominates a subject for admission.
func (h *UsageHandler) GetMyBudgets(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	orgID, ok := h.currentStatusOrg(c, user.ID)
	if !ok {
		return
	}
	out := gin.H{"organization_id": orgID, "budgets": []myBudget{}}
	if orgID == nil || h.limitService == nil {
		c.JSON(http.StatusOK, out)
		return
	}
	ctx := c.Request.Context()
	now := time.Now()
	type subject struct {
		team *myBudgetTeam
		s    usagelimits.Subject
	}
	subjects := []subject{{s: usagelimits.Subject{UserID: user.ID, OrganizationID: orgID}}}
	if h.teamService != nil {
		teams, err := h.teamService.ListTeamsForUser(ctx, *orgID, user.ID)
		if err != nil {
			responses.HandleError(c, err, "failed to load your teams")
			return
		}
		for _, t := range teams {
			id := t.ID
			subjects = append(subjects, subject{team: &myBudgetTeam{ID: t.ID, Name: t.Name}, s: usagelimits.Subject{UserID: user.ID, OrganizationID: orgID, TeamID: &id}})
		}
	}
	seen := map[string]bool{}
	budgets := []myBudget{}
	for _, sub := range subjects {
		status, err := h.limitService.CurrentStatus(ctx, usagelimits.CheckRequest{Subject: sub.s, Match: usagelimits.Match{AllTraffic: true}, Amount: usagelimits.Amount{Requests: 1}, Now: now})
		if err != nil {
			responses.HandleError(c, err, "failed to load your budgets")
			return
		}
		for _, d := range status.Decisions {
			key := fmt.Sprintf("%d/%s", d.Policy.ID, d.SubjectKey)
			if seen[key] {
				continue
			}
			seen[key] = true
			b := myBudget{
				Policy: d.Policy, SubjectKey: d.SubjectKey, Used: d.Used, Reserved: d.Reserved, Remaining: d.Remaining,
				Limit: d.Limit, PeriodStart: d.PeriodStart, PeriodEnd: d.PeriodEnd, NextReleaseUSD: d.NextReleaseUSD,
			}
			switch d.Policy.ScopeKind {
			case usagelimits.ScopeTeam:
				b.AppliesVia, b.Team = "team", sub.team
			case usagelimits.ScopeUser:
				b.AppliesVia = "member"
			default:
				b.AppliesVia = "organization"
			}
			if d.Policy.ScopeKind == usagelimits.ScopePlatform {
				b.AppliesVia = "platform"
			}
			// A per-member allowance is already the caller's own spend.
			if d.SubjectKey == usagelimits.SharedSubjectKey {
				own, err := h.limitService.OwnSpend(ctx, d.Policy, user.ID, now)
				if err != nil {
					responses.HandleError(c, err, "failed to load your spend")
					return
				}
				b.YourSpendUSD = own
			} else {
				b.YourSpendUSD = d.Used.CostUSD
			}
			budgets = append(budgets, b)
		}
	}
	order := map[string]int{"member": 0, "team": 1, "organization": 2, "platform": 3}
	sort.SliceStable(budgets, func(i, j int) bool { return order[budgets[i].AppliesVia] < order[budgets[j].AppliesVia] })
	out["budgets"] = budgets
	c.JSON(http.StatusOK, out)
}
