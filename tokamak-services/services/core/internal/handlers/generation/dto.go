package generation

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billinggeneration"
	"tokamak/core/internal/responses/usagecost"
)

// ── The wire shape (plan §4.6, OpenRouter parity) ──────────────────────────
//
// Field names follow OpenRouter's `/api/v1/generation` WHERE THE MEANING IS THE
// SAME, and diverge — visibly — where it is not. Borrowing a name for a
// different quantity is the worst of both worlds: a client that trusted the
// familiar name reads the wrong number and never finds out.
//
//	same meaning, same name:   id · model · streamed · total_cost ·
//	                           native_tokens_prompt · native_tokens_completion ·
//	                           provider_name
//	different meaning, our own name: latency_ms (see the field note)
//	no counterpart upstream:   billing_status · resolution · rated_cost ·
//	                           authorized_amount · serving_provider ·
//	                           client_request_id
//
// Every money field is an exact JSON number, for the reason usagecost documents:
// a `numeric(24,12)` charge marshalled through float64 is a rounded charge, and
// this is the surface a customer reconciles a balance against.

type envelope struct {
	Data generationDTO `json:"data"`
}

type listEnvelope struct {
	Data []generationDTO `json:"data"`
	// HasMore says the page filled. It is deliberately not a total: counting every
	// generation under a correlation value would scan the whole index for a number
	// nobody paginates on.
	HasMore bool `json:"has_more"`
}

type generationDTO struct {
	// ID is the canonical execution id — the same value the inference response
	// returns as `execution_id` and in the `X-Tokamak-Execution-Id` header.
	ID string `json:"id"`

	// ClientRequestID is the caller's own correlation value (A0 EX-5). NON-UNIQUE
	// by construction: it is echoed here so a caller can confirm what they sent,
	// never so anything can key on it.
	ClientRequestID *string `json:"client_request_id,omitempty"`

	// BillingStatus is the closed vocabulary shared with `usage.cost_details`:
	// final · pending · not_billed · cancelled.
	BillingStatus string `json:"billing_status"`

	// Resolution is the settlement's own word — CAPTURE, RELEASE or
	// SHADOW_OBSERVATION — and is absent until one exists. It is published
	// alongside BillingStatus rather than folded into it because a support
	// engineer looking at a surprising status needs the underlying fact.
	Resolution string `json:"resolution,omitempty"`

	// AdmissionKind, BillingMode and AttemptState are the facts BillingStatus is
	// derived from (AT-1, AT-2). Absent on a generation billing never admitted,
	// where there is no attempt row to read them from.
	AdmissionKind string `json:"admission_kind,omitempty"`
	BillingMode   string `json:"billing_mode,omitempty"`
	AttemptState  string `json:"attempt_state,omitempty"`

	// TotalCost is the CUSTOMER CHARGE (AT-30) — what was debited, not what the
	// generation cost the platform. Absent while the charge is undecided, because
	// a rendered zero would be a claim rather than a silence.
	TotalCost json.Number `json:"total_cost,omitempty"`

	// RatedCost is what the observed usage costs at the frozen pricing version.
	// On a capped capture it is LARGER than TotalCost, and the difference is
	// platform loss (AT-28d) rather than anything the customer owes. Present only
	// where a rated figure genuinely exists (AT-28l).
	RatedCost json.Number `json:"rated_cost,omitempty"`

	// AuthorizedAmount is the risk CEILING the request was admitted under. Never
	// an invoice and never a default charge (AT-27); it is published so a caller
	// refused for exceeding it can see the bound.
	AuthorizedAmount json.Number `json:"authorized_amount,omitempty"`

	Currency string `json:"currency,omitempty"`

	// PricingVersion and SettlementPolicyVersion are frozen at admission (AT-40),
	// so they say which catalog and which billability matrix this generation was
	// priced under — not today's.
	PricingVersion          string `json:"pricing_version,omitempty"`
	SettlementPolicyVersion string `json:"settlement_policy_version,omitempty"`

	// Model is the public model id the caller requested. UpstreamModel is what
	// actually executed, which differs whenever routing resolved a different
	// provider model or a fallback fired.
	Model         string `json:"model,omitempty"`
	UpstreamModel string `json:"upstream_model,omitempty"`

	// ProviderName is the analytics label on the usage row. ServingProvider is the
	// provider whose evidence justified the settlement, which after a fallback is
	// NOT the one admission started with — and it is the AZ-29 breaker's key
	// component, so the two are published separately rather than collapsed.
	ProviderName    string `json:"provider_name,omitempty"`
	ServingProvider string `json:"serving_provider,omitempty"`

	// ProviderRequestID is the upstream provider's own id for the interaction —
	// what a support ticket to that provider is opened with.
	ProviderRequestID string `json:"provider_request_id,omitempty"`

	Streamed bool `json:"streamed"`

	// The provider-native token counts, as reported. Absent entirely when no usage
	// row exists yet, rather than rendered as zeros: "not measured" and "measured
	// as nothing" are different answers.
	NativeTokensPrompt     *int `json:"native_tokens_prompt,omitempty"`
	NativeTokensCompletion *int `json:"native_tokens_completion,omitempty"`
	NativeTokensCacheRead  *int `json:"native_tokens_cache_read,omitempty"`
	NativeTokensCacheWrite *int `json:"native_tokens_cache_write,omitempty"`
	NativeTokensTotal      *int `json:"native_tokens_total,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	// ProviderFirstContactAt and SettledAt are the two timestamps core actually
	// records on the money path.
	ProviderFirstContactAt *time.Time `json:"provider_first_contact_at,omitempty"`
	SettledAt              *time.Time `json:"settled_at,omitempty"`

	// LatencyMs is provider-first-contact to settlement.
	//
	// IT IS NOT OpenRouter's `latency`, which is time to first token, and it is
	// named differently for exactly that reason: this build records no
	// first-token timestamp anywhere, and reporting a different span under the
	// familiar name would be a plausible wrong number. Absent whenever either end
	// is missing.
	LatencyMs *int64 `json:"latency_ms,omitempty"`
}

func toDTO(g billinggeneration.Generation) generationDTO {
	dto := generationDTO{
		ID:                      g.ExecutionID.String(),
		ClientRequestID:         g.ClientRequestID,
		BillingStatus:           string(g.Status),
		Resolution:              g.Resolution,
		AdmissionKind:           g.AdmissionKind,
		BillingMode:             g.BillingMode,
		AttemptState:            g.AttemptState,
		Currency:                g.Money.Currency,
		PricingVersion:          g.Money.PricingVersion,
		SettlementPolicyVersion: g.Money.SettlementPolicyVersion,
		Model:                   g.Model,
		UpstreamModel:           g.RoutingTarget,
		ProviderName:            g.Provider,
		ServingProvider:         g.ServingProvider,
		ProviderRequestID:       g.ProviderRequestID,
		Streamed:                g.Streamed,
		CreatedAt:               g.CreatedAt,
		ProviderFirstContactAt:  g.ProviderFirstContactAt,
		SettledAt:               g.SettledAt,
		LatencyMs:               g.LatencyMs,
	}
	dto.TotalCost = amount(g.Money.CustomerCharge)
	dto.RatedCost = amount(g.Money.RatedActual)
	dto.AuthorizedAmount = amount(g.Money.AuthorizedAmount)

	if g.Usage != nil {
		dto.NativeTokensPrompt = intPtr(g.Usage.PromptTokens)
		dto.NativeTokensCompletion = intPtr(g.Usage.CompletionTokens)
		dto.NativeTokensCacheRead = intPtr(g.Usage.CacheReadTokens)
		dto.NativeTokensCacheWrite = intPtr(g.Usage.CacheWriteTokens)
		dto.NativeTokensTotal = intPtr(g.Usage.TotalTokens)
	}
	return dto
}

// amount renders an optional money field through the same exact-digits path the
// inference response uses, so the two surfaces cannot disagree about a charge.
func amount(d *decimal.Decimal) json.Number {
	if d == nil {
		return ""
	}
	return usagecost.Amount(*d)
}

func intPtr(v int) *int { return &v }
