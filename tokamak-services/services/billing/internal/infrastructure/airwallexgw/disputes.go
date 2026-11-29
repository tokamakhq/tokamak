package airwallexgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// Disputes (plan §5.7): the stage × status mapping into the existing
// DisputeState machine, the complete per-payment listing, and the discovery
// pass's time-windowed listing.

type disputeObject struct {
	ID               string `json:"id"`
	PaymentIntentID  string `json:"payment_intent_id"`
	PaymentAttemptID string `json:"payment_attempt_id"`
	Stage            string `json:"stage"`
	Status           string `json:"status"`
	Reason           struct {
		Type string `json:"type"`
	} `json:"reason"`
	Amount    json.Number `json:"amount"`
	Currency  string      `json:"currency"`
	DueAt     string      `json:"due_at"`
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
}

type disputeList struct {
	Items     []disputeObject `json:"items"`
	PageAfter string          `json:"page_after"`
}

// DisputeStateOf maps stage × status onto the DisputeState machine (plan §5.7's
// table). The one financial assumption — that a CHARGEBACK-stage dispute has
// debited the merchant balance — is plan §10 Q2; the PRE-CHARGEBACK row that
// depends on the OTHER half of that answer (ACCEPTED / EXPIRED / LOST) is
// UNMAPPED, which the drain records as a refusal and pages, so no automatic
// debit and no double accounting happens on an unconfirmed fact. An unrecognised
// pair is unmapped too, as every adapter's is.
func DisputeStateOf(stage, status string) billing.DisputeState {
	st := strings.ToUpper(strings.TrimSpace(stage))
	su := strings.ToUpper(strings.TrimSpace(status))
	switch st {
	case "RFI":
		switch su {
		case "REQUIRES_RESPONSE", "CHALLENGED", "PENDING_CLOSURE", "PENDING_DECISION":
			return billing.DisputeWarning
		case "EXPIRED", "REVERSED", "WON", "ACCEPTED":
			return billing.DisputeWarningClosed
		}
	case "PRE-CHARGEBACK", "PRE_CHARGEBACK":
		switch su {
		case "REQUIRES_RESPONSE", "CHALLENGED":
			return billing.DisputeWarning
		case "REVERSED", "WON":
			return billing.DisputeWarningClosed
		case "ACCEPTED", "EXPIRED", "LOST":
			// Q2: parked, not guessed.
			return ""
		}
	case "CHARGEBACK", "PRE-ARBITRATION", "PRE_ARBITRATION", "ARBITRATION":
		switch su {
		case "REQUIRES_RESPONSE":
			return billing.DisputeNeedsResponse
		case "CHALLENGED", "PENDING_CLOSURE", "PENDING_DECISION":
			return billing.DisputeUnderReview
		case "WON", "REVERSED":
			return billing.DisputeWon
		case "LOST", "ACCEPTED", "EXPIRED":
			return billing.DisputeLost
		}
	}
	return ""
}

// ReadDispute: `GET /api/v1/pa/payment_disputes/{id}`, with the intent's metadata
// as the cross-check fields (a dispute carries no metadata of ours).
func (g *Gateway) ReadDispute(ctx context.Context, disputeID string) (billing.ProviderDisputeFacts, error) {
	if strings.TrimSpace(disputeID) == "" {
		return billing.ProviderDisputeFacts{}, errors.New("airwallexgw: a dispute id is required")
	}
	var d disputeObject
	if err := g.call(ctx, "retrieve dispute", http.MethodGet, "/api/v1/pa/payment_disputes/"+urlEscape(disputeID), nil, &d); err != nil {
		return billing.ProviderDisputeFacts{}, err
	}
	facts, err := g.disputeToDomain(ctx, d, true)
	if err != nil {
		return billing.ProviderDisputeFacts{}, err
	}
	facts.Source = "reconcile:dispute.retrieve"
	return facts, nil
}

func (g *Gateway) disputeToDomain(ctx context.Context, d disputeObject, withIntent bool) (billing.ProviderDisputeFacts, error) {
	amount, err := g.minorOf("dispute.amount", d.Amount, d.Currency)
	if err != nil {
		return billing.ProviderDisputeFacts{}, err
	}
	f := billing.ProviderDisputeFacts{
		Provider:    billing.ProviderAirwallex,
		DisputeID:   d.ID,
		ChargeID:    d.PaymentAttemptID,
		IntentID:    d.PaymentIntentID,
		Status:      strings.ToUpper(d.Stage) + "/" + strings.ToUpper(d.Status),
		State:       DisputeStateOf(d.Stage, d.Status),
		Reason:      d.Reason.Type,
		AmountMinor: amount,
		Currency:    strings.ToUpper(d.Currency),
		Livemode:    g.Livemode(),
	}
	if t, terr := parseAirwallexTime(d.CreatedAt); terr == nil {
		f.OpenedAt = t
	}
	if t, terr := parseAirwallexTime(d.DueAt); terr == nil {
		due := t
		f.EvidenceDue = &due
	}
	if withIntent && d.PaymentIntentID != "" {
		var pi intentObject
		if err := g.call(ctx, "retrieve payment intent", http.MethodGet, "/api/v1/pa/payment_intents/"+urlEscape(d.PaymentIntentID), nil, &pi); err != nil {
			return billing.ProviderDisputeFacts{}, err
		}
		f.DepositID = pi.Metadata[metaDepositID]
		f.SubjectID = pi.Metadata[metaSubjectID]
		f.Binding = pi.Metadata[billing.BindingMetadataKey]
	}
	return f, nil
}

// Dispute listing budgets (plan §5.7): 200 per page, at most 5 pages per call,
// one 20 s timeout around the whole call.
const (
	disputePageSize      = 200
	disputeListMaxPages  = 5
	disputeListTimeout   = 20 * time.Second
	discoveryMaxPages    = 10
	discoveryPassTimeout = 60 * time.Second
)

// ListChargeDisputes(attemptID): the attempt is read for its intent, the intent's
// disputes are listed by cursor until `page_after` is empty, filtered to the
// attempt. `Complete` is true only when paging finished; exceeding the page
// budget is a refusal with a page, never a partial list.
func (g *Gateway) ListChargeDisputes(ctx context.Context, attemptID string) (billing.ProviderDisputeListing, error) {
	if strings.TrimSpace(attemptID) == "" {
		return billing.ProviderDisputeListing{}, errors.New("airwallexgw: a payment attempt id is required")
	}
	at, err := g.readAttempt(ctx, attemptID)
	if err != nil {
		return billing.ProviderDisputeListing{}, err
	}
	return g.listDisputesForIntent(ctx, at.PaymentIntentID, attemptID)
}

func (g *Gateway) listDisputesForIntent(ctx context.Context, intentID, attemptID string) (billing.ProviderDisputeListing, error) {
	if intentID == "" {
		return billing.ProviderDisputeListing{Complete: true}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, disputeListTimeout)
	defer cancel()
	var (
		out   []billing.ProviderDisputeFacts
		after string
	)
	for page := 0; ; page++ {
		if page >= disputeListMaxPages {
			return billing.ProviderDisputeListing{Disputes: out, Complete: false}, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "airwallexgw: more than " + itoa(disputeListMaxPages*disputePageSize) +
					" disputes against intent " + intentID + "; refusing to act on an incomplete listing",
				Rule: "B4a-gate", Alert: billingcontract.AlertPage, Retryable: true,
			}
		}
		path := "/api/v1/pa/payment_disputes?payment_intent_id=" + queryEscape(intentID) + "&size=" + itoa(disputePageSize)
		if after != "" {
			path += "&page=" + queryEscape(after)
		}
		var list disputeList
		if err := g.call(ctx, "list disputes", http.MethodGet, path, nil, &list); err != nil {
			return billing.ProviderDisputeListing{}, err
		}
		for _, d := range list.Items {
			if attemptID != "" && d.PaymentAttemptID != "" && d.PaymentAttemptID != attemptID {
				continue
			}
			facts, derr := g.disputeToDomain(ctx, d, false)
			if derr != nil {
				return billing.ProviderDisputeListing{}, derr
			}
			facts.Source = "reconcile:dispute.list"
			out = append(out, facts)
		}
		if list.PageAfter == "" {
			return billing.ProviderDisputeListing{Disputes: out, Complete: true}, nil
		}
		if list.PageAfter == after {
			// A repeated cursor cannot establish a complete listing.
			return billing.ProviderDisputeListing{Disputes: out, Complete: false}, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "airwallexgw: the dispute list for intent " + intentID + " repeated its cursor",
				Rule:    "B4a-gate", Alert: billingcontract.AlertPage, Retryable: true,
			}
		}
		after = list.PageAfter
	}
}

// DiscoveredDispute is one item of a discovery window (plan §5.7).
// DiscoverDisputes lists every dispute updated inside [from, to] (plan §5.7):
// `from_updated_at`/`to_updated_at`, `size=200`, cursor paging until `page_after`
// is empty or the pass's budget (10 pages) is spent, under one 60 s timeout. It
// assumes NOTHING about the order items come in; every item is processed
// idempotently by the caller. Cursor completeness is the provider's promise
// (plan §10 Q11), not this method's.
func (g *Gateway) DiscoverDisputes(ctx context.Context, from, to time.Time) (billing.DisputeDiscovery, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryPassTimeout)
	defer cancel()
	var (
		res   billing.DisputeDiscovery
		after string
	)
	for page := 0; page < discoveryMaxPages; page++ {
		path := "/api/v1/pa/payment_disputes?from_updated_at=" + queryEscape(rfc3339(from)) +
			"&to_updated_at=" + queryEscape(rfc3339(to)) + "&size=" + itoa(disputePageSize)
		if after != "" {
			path += "&page=" + queryEscape(after)
		}
		var list disputeList
		if err := g.call(ctx, "discover disputes", http.MethodGet, path, nil, &list); err != nil {
			return res, err
		}
		res.Pages++
		for _, d := range list.Items {
			facts, derr := g.disputeToDomain(ctx, d, true)
			if derr != nil {
				return res, derr
			}
			facts.Source = "discovery:dispute.list"
			item := billing.DiscoveredDispute{Facts: facts}
			if t, terr := parseAirwallexTime(d.UpdatedAt); terr == nil {
				item.UpdatedAt = t
			}
			res.Disputes = append(res.Disputes, item)
		}
		if list.PageAfter == "" {
			res.Complete = true
			return res, nil
		}
		if list.PageAfter == after {
			// A repeated cursor must not advance the discovery watermark.
			return res, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "airwallexgw: the dispute discovery listing repeated its cursor",
				Rule:    "B4a-gate", Alert: billingcontract.AlertPage, Retryable: true,
			}
		}
		after = list.PageAfter
	}
	return res, nil
}
