package usagelimitguard

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/refusaldialect"
	"tokamak/core/internal/handlers/usagemeta"
)

func EstimateAmount(model, provider string, inputTokens, outputTokens int64) usagelimits.Amount {
	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	totalTokens := inputTokens + outputTokens
	cost := usagetracking.EstimateCost(usagetracking.UsageEvent{
		Model:        model,
		Provider:     provider,
		InputTokens:  int(inputTokens),
		OutputTokens: int(outputTokens),
		TotalTokens:  int(totalTokens),
	})
	return usagelimits.Amount{
		Requests:    1,
		TotalTokens: totalTokens,
		CostUSD:     cost,
	}
}

func CheckAndReserve(
	ctx context.Context,
	reqCtx *gin.Context,
	service *usagelimits.Service,
	userID uint,
	match usagelimits.Match,
	amount usagelimits.Amount,
) (*usagelimits.CheckResult, error) {
	if service == nil {
		return &usagelimits.CheckResult{Allowed: true}, nil
	}
	subject := ResolveSubject(ctx, reqCtx, service, userID)
	return CheckAndReserveSubject(ctx, service, subject, match, amount)
}

func ResolveSubject(ctx context.Context, reqCtx *gin.Context, service *usagelimits.Service, userID uint) usagelimits.Subject {
	if service == nil {
		return usagelimits.Subject{UserID: userID}
	}
	var teamID *uint
	if reqCtx != nil && reqCtx.Request != nil {
		teamID = usagetracking.PrincipalTeamID(reqCtx.Request.Context())
	}
	subject := service.ResolveSubject(ctx, userID, principalOrgID(reqCtx), teamID)
	ApplyAgentTags(reqCtx, &subject.Agent, &subject.Tags, &subject.MalformedTagKeys)
	return subject
}

// ApplyAgentTags marks a request on an agent's key and reads its request tags
// for that agent's budgets (usagelimits/tags.go). Both come only from the
// request itself: Agent from the gateway-signed service-account claim, never
// a header, so a personal key's tags stay labels whatever they say.
func ApplyAgentTags(reqCtx *gin.Context, agent *bool, tags, malformedKeys *[]string) {
	*agent, *tags, *malformedKeys = false, nil, nil
	if reqCtx == nil || reqCtx.Request == nil {
		return
	}
	ar, ok := contract.AuthorizedRequestFromRequestContext(reqCtx.Request.Context())
	if !ok || ar.Principal.ServiceAccountID == "" {
		return
	}
	*agent = true
	h := reqCtx.Request.Header
	*tags, *malformedKeys = usagelimits.ParseRequestTags(append(append([]string{}, h.Values(usagemeta.TagHeader)...), h.Values(usagemeta.TagHeaderAlias)...))
}

// PrincipalOrgID is principalOrgID for callers outside this package that must
// agree with usage attribution on which organization a request belongs to.
func PrincipalOrgID(reqCtx *gin.Context) *uint { return principalOrgID(reqCtx) }

// principalOrgID returns the authenticated principal's organization, as
// resolved by the auth middleware ("organization_id" context key). Usage
// attribution must never trust a client-supplied header here:
// usagelimits.ResolveSubject applies the explicit org without a membership
// check, so a spoofable header would let a caller charge quota — and
// attribute usage rows — to an arbitrary organization. (The previous
// X-Tokamak-Organization-ID header was exactly that, and nothing legitimate
// ever sent it; multi-org users therefore always fell through to the
// ambiguous nil fallback.)
func principalOrgID(reqCtx *gin.Context) *uint {
	if reqCtx == nil {
		return nil
	}
	value, ok := reqCtx.Get("organization_id")
	if !ok {
		return nil
	}
	if id, ok := value.(uint); ok && id > 0 {
		return &id
	}
	return nil
}

func CheckAndReserveSubject(
	ctx context.Context,
	service *usagelimits.Service,
	subject usagelimits.Subject,
	match usagelimits.Match,
	amount usagelimits.Amount,
) (*usagelimits.CheckResult, error) {
	if service == nil {
		return &usagelimits.CheckResult{Allowed: true}, nil
	}
	return service.CheckAndReserve(ctx, usagelimits.CheckRequest{
		Subject: subject,
		Match:   match,
		Amount:  amount,
		Now:     time.Now(),
	})
}

func ReservationGroupID(result *usagelimits.CheckResult) *string {
	if result == nil {
		return nil
	}
	return result.ReservationGroupID
}

func Cancel(ctx context.Context, service *usagelimits.Service, result *usagelimits.CheckResult) {
	groupID := ReservationGroupID(result)
	if service == nil || groupID == nil || strings.TrimSpace(*groupID) == "" {
		return
	}
	_ = service.CancelReservationGroup(ctx, *groupID)
}

func Finalize(ctx context.Context, service *usagelimits.Service, result *usagelimits.CheckResult, amount usagelimits.Amount) {
	groupID := ReservationGroupID(result)
	if service == nil || groupID == nil || strings.TrimSpace(*groupID) == "" {
		return
	}
	_ = service.FinalizeReservationGroup(ctx, *groupID, amount)
}

// FinalizeActual converts an outstanding reservation into real usage using the
// token counts the request actually produced.
//
// usagetracking.Record normally does this as part of writing the token_usage
// row. When that write fails after retries the row is lost but the reservation
// is still held, so the caller's quota would stay charged until the window
// expires (five hours by default). Callers that record usage asynchronously
// use this to release the reservation on that failure path.
func FinalizeActual(ctx context.Context, service *usagelimits.Service, result *usagelimits.CheckResult, totalTokens int, costUSD decimal.Decimal) {
	Finalize(ctx, service, result, usagelimits.Amount{
		Requests:    1,
		TotalTokens: int64(totalTokens),
		CostUSD:     costUSD,
	})
}

// ── Group-id forms, for the billing admission path (PR C1) ──────────────────
//
// The functions above take a *usagelimits.CheckResult, which is what the handler
// gets back when IT calls CheckAndReserve. Once billing is switched on the
// reservation is taken by the admission coordinator instead — inside the same
// transaction as the attempt row, which is ADR-0002 AT-6 — and what comes back is
// the reservation GROUP ID recorded on that row, not a CheckResult.
//
// So the compensating calls need a group-id form. The alternative was for the
// handler to branch on whether billing was on and call a different pair of
// functions in each arm, which is exactly the shape that leaves one arm untested:
// the reservation would be released correctly in the mode CI exercises and leaked
// in the other.

// CancelGroup releases a reservation by group id. Nil, empty and unknown groups
// are no-ops, so a caller need not know which mode reserved.
func CancelGroup(ctx context.Context, service *usagelimits.Service, groupID *string) {
	if service == nil || groupID == nil || strings.TrimSpace(*groupID) == "" {
		return
	}
	_ = service.CancelReservationGroup(ctx, *groupID)
}

// FinalizeGroup discharges a reservation by group id at the given amount.
func FinalizeGroup(ctx context.Context, service *usagelimits.Service, groupID *string, amount usagelimits.Amount) {
	if service == nil || groupID == nil || strings.TrimSpace(*groupID) == "" {
		return
	}
	_ = service.FinalizeReservationGroup(ctx, *groupID, amount)
}

// FinalizeActualGroup is FinalizeActual's group-id form: the provider WAS reached
// but the usage row could not be written, so the reservation is discharged at the
// counts the request actually produced rather than cancelled. Cancelling there
// would give back capacity for work that really happened.
func FinalizeActualGroup(ctx context.Context, service *usagelimits.Service, groupID *string, totalTokens int, costUSD decimal.Decimal) {
	FinalizeGroup(ctx, service, groupID, usagelimits.Amount{
		Requests:    1,
		TotalTokens: int64(totalTokens),
		CostUSD:     costUSD,
	})
}

func WriteLimitExceeded(reqCtx *gin.Context, err error) bool {
	var exceeded *usagelimits.LimitExceededError
	if !errors.As(err, &exceeded) || exceeded == nil || exceeded.Result == nil {
		return false
	}
	result := exceeded.Result
	if result.TagRefusal != nil {
		// Not an exhausted allowance: the request does not say whose it is.
		// 400, no Retry-After — retrying the same request changes nothing.
		refusal := result.TagRefusal
		budget := gin.H{"policy_id": refusal.PolicyID, "scope_kind": usagelimits.ScopeAgent, "tag_key": refusal.TagKey, "reason": refusal.Reason}
		if refusal.PolicyName != nil {
			budget["name"] = *refusal.PolicyName
		}
		reqCtx.JSON(http.StatusBadRequest, refusaldialect.Envelope(refusaldialect.Of(reqCtx),
			http.StatusBadRequest, "budget_tag_required", exceeded.Error(), gin.H{"budget": budget}))
		return true
	}
	if result.ResetAt != nil {
		reqCtx.Header("X-RateLimit-Reset", strconv.FormatInt(result.ResetAt.Unix(), 10))
	}
	if result.RetryAfterSeconds > 0 {
		retryAfter := strconv.FormatInt(result.RetryAfterSeconds, 10)
		reqCtx.Header("Retry-After", retryAfter)
		reqCtx.Header("X-RateLimit-Retry-After", retryAfter)
	}
	if len(result.Violations) > 0 {
		v := result.Violations[0]
		reqCtx.Header("X-RateLimit-Scope", string(v.Policy.ScopeKind))
		if v.Policy.LimitUSD != nil {
			reqCtx.Header("X-RateLimit-Limit-Cost-USD", v.Policy.LimitUSD.String())
			reqCtx.Header("X-RateLimit-Remaining-Cost-USD", v.Remaining.CostUSD.String())
		}
		if v.Policy.LimitRequests != nil {
			reqCtx.Header("X-RateLimit-Limit-Requests", strconv.FormatInt(*v.Policy.LimitRequests, 10))
			reqCtx.Header("X-RateLimit-Remaining-Requests", strconv.FormatInt(v.Remaining.Requests, 10))
		}
		if v.Policy.LimitTotalTokens != nil {
			reqCtx.Header("X-RateLimit-Limit-Tokens", strconv.FormatInt(*v.Policy.LimitTotalTokens, 10))
			reqCtx.Header("X-RateLimit-Remaining-Tokens", strconv.FormatInt(v.Remaining.TotalTokens, 10))
		}
	}
	siblings := gin.H{"result": result}
	if len(result.Violations) > 0 {
		// The budget that refused, in the terms its page uses, so a client can
		// say which one and when it frees up without reading the full result.
		v := result.Violations[0]
		budget := gin.H{
			"policy_id":   v.Policy.ID,
			"scope_kind":  v.Policy.ScopeKind,
			"window_kind": usagelimits.NormalizedWindowKind(v.Policy.WindowKind),
			"mode":        v.Policy.EnforcementMode,
		}
		if v.Policy.Name != nil {
			budget["name"] = *v.Policy.Name
		}
		if result.ResetAt != nil {
			budget["resets_at"] = result.ResetAt.UTC()
		}
		if v.Policy.LimitUSD != nil {
			budget["remaining_usd"] = v.Remaining.CostUSD.StringFixed(6)
		}
		siblings["budget"] = budget
	}
	// The flat AZ-30 envelope unless the route answers refusals in its own
	// dialect (refusaldialect, B3); `result` and `budget` stay top-level
	// siblings either way.
	reqCtx.JSON(http.StatusTooManyRequests, refusaldialect.Envelope(refusaldialect.Of(reqCtx),
		http.StatusTooManyRequests, "usage_limit_exceeded", exceeded.Error(), siblings))
	return true
}
