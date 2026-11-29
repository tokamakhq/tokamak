package billingadmission

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tokamak/core/internal/domain/billingattempt"
)

// ── The call shape C1 will use ──────────────────────────────────────────────
//
// C0 does not wire the coordinator into the four inference handlers; that is
// C1. What C0 owes C1 is a seam that is hard to use incorrectly, because the
// ordering constraints here are not stylistic — getting them wrong is how money
// leaks:
//
//	dec, err := coordinator.Admit(ctx, billingadmission.AdmitRequest{
//	    BillingSubjectID: subject,               // A0 BS-1, translated once here
//	    CredentialID:     cred,                  // A0 PB-7
//	    ClientRequestID:  clientReqID,           // A0 EX-5, optional, non-unique
//	    Classification:   billingroute.MustLookup("POST", "/v1/chat/completions"),
//	    MaxAmount:        ceiling,               // AZ-27, bounded
//	    CostIsBoundable:  boundable,
//	    PricingVersion:   pricingVersion,
//	    Limit:            limitReq,
//	})
//	if err != nil { return err }                      // infrastructure failure
//	switch {
//	case dec.Bypassed:
//	    // mode DISABLED: behave exactly as before billing existed, including
//	    // calling the existing usagelimitguard helper as the handler does today.
//	case dec.LimitExceeded():
//	    return usagelimitguard.WriteLimitExceeded(c, dec.Limit.Err)   // 429
//	case !dec.Proceed:
//	    return writeBillingRefusal(c, dec.Refusal)                    // 402/403/422/503
//	}
//
//	plan := billingadmission.ProviderPlan{ProviderKey: p.Key, ProviderModel: &m}
//	err = coordinator.Dispatch(ctx, dec, plan,
//	    func(ctx context.Context, key billingadmission.ProviderRequestKey) (ProviderContact, error) {
//	        resp, err := provider.Call(ctx, req, provider.WithIdempotencyKey(key.Key))
//	        return ProviderContact{ProviderKey: p.Key, RequestID: resp.RequestID, ...}, err
//	    })
//
// A FALLBACK to a second provider is the same call with plan.Fallback set. It
// must be set: the default is "this is a retry of the interaction already
// recorded", which resumes the committed request key rather than minting a new
// one.
//
// Four rules the seam enforces so a handler cannot get them wrong:
//
//  1. DISPATCHING is committed BEFORE the outbound call is issued (AT-7). The
//     transaction buys nothing except the ability to distinguish NEVER CONTACTED
//     from UNKNOWN, which is exactly why it cannot be skipped or deferred.
//  2. A failure after the call was issued STRANDS; it never cancels (AT-8).
//     There is no path from DISPATCHING to CANCELLED in v1, because a
//     client-side error cannot prove no byte reached the provider.
//  3. A retry presents the SAME provider request key, and a fallback a new one.
//     The key is what stops a provider that honours request idempotency from
//     billing one generation twice, so which of the two a call is cannot be left
//     to inference — hence the explicit flag.
//  4. Neither call may run inside the caller's own transaction. Inside one
//     nothing above is durable when the provider is contacted (AT-31), and the
//     refusal is ErrAmbientTransaction.
//
// Settlement is NOT part of this seam. C2 owns it, and it is deliberately not
// expressible here: AT-17 makes settlement one transaction that writes the
// resolution, the token_usage row, the limit finalize and the outbox envelope
// together, and a handler-facing helper that wrote only some of those would be
// the partial settlement AT-17 forbids.

// DispatchFunc issues the outbound provider call and reports what the provider
// said. A non-nil error means the call failed or its outcome is unknown — the
// two are indistinguishable from here, which is the whole reason AT-8 exists.
//
// The RequestKey it receives is minted and COMMITTED by core before the call,
// for the same reason charge_event_id is minted before Authorize (AZ-6): a lost
// response has to leave core holding the key it needs to ask again. A caller
// whose provider honours request idempotency MUST pass it through, so a
// crash-retry cannot be billed twice by the provider.
type DispatchFunc func(ctx context.Context, key ProviderRequestKey) (ProviderContact, error)

// ProviderRequestKey identifies one provider interaction, durably, before it
// happens.
type ProviderRequestKey struct {
	// Key is the core-minted idempotency value to present to the provider.
	Key uuid.UUID

	// ChildSeq is the provider child this call belongs to, so the caller can
	// annotate the right row afterwards.
	ChildSeq int
}

// ProviderPlan is what core knows about the provider it is about to call, before
// it calls it. It is the input to the child record that must exist first.
type ProviderPlan struct {
	ProviderKey   string
	ProviderModel *string

	// PricingVersion is the CHILD's own (AT-13). Empty inherits the attempt's; a
	// fallback to a differently-priced provider must set its own, or it would be
	// rated against a catalog that never applied to it.
	PricingVersion  string
	PricingSnapshot []byte

	// Fallback declares that this call is a NEW provider interaction following one
	// that has already resolved (AT-13), rather than a retry of one.
	//
	// IT HAS TO BE EXPLICIT, because the two are indistinguishable from the inside
	// and they must not be treated alike. A retry — a crash-retry, a handler retry
	// loop, a duplicated Dispatch — has to present the SAME provider request key,
	// or a provider that honours request idempotency bills the generation twice.
	// A fallback has to present a NEW one, because it is genuinely a second
	// interaction and two rows sharing a key would be one interaction recorded
	// twice (which a settlement summing the children would double-count).
	//
	// Defaulting to "retry" is the safe half of the choice: minting a fresh key
	// when one interaction is already outstanding is the only one of the two
	// mistakes that costs the customer money. So the flag turns duplication ON,
	// with an explicit declaration, and the coordinator refuses it while a previous
	// interaction is unresolved.
	Fallback bool
}

// Dispatch runs saga steps S5 through S7 around the caller's provider call.
//
// It exists so the ordering cannot be got wrong by accident. A handler that
// called the provider first and recorded DISPATCHING afterwards would compile
// and pass every functional test, and would leak money only under crashes.
func (c *Coordinator) Dispatch(ctx context.Context, dec Decision, plan ProviderPlan, fn DispatchFunc) error {
	if fn == nil {
		return fmt.Errorf("billingadmission: Dispatch needs a provider call")
	}
	// AT-7, and it is AT-31's argument one state later.
	//
	// The Admit-side rejection is not enough on its own: a handler can perfectly
	// well admit outside a transaction and then open one around the provider call
	// (a handler that writes its own request log, say). Inside an ambient
	// transaction the unit of work below reuses it flatly, so DISPATCHING and the
	// child are NOT durable when the outbound call goes out. An outer rollback then
	// restores durable ADMITTED after the provider was served — and from the row
	// alone non-contact looks structural, so the reaper is entitled to cancel a
	// hold for a request that was answered. That is the exact leak DISPATCHING
	// costs a transaction to prevent, arriving through the transaction itself.
	//
	// The check is BEFORE the Bypassed branch on purpose. Mode DISABLED writes no
	// bookkeeping, so the rejection buys nothing there — but a guard that only
	// exists once billing is switched on is a guard nobody has run, and the whole
	// point of minting a request key in both modes is that the two paths stay
	// identical.
	if err := c.refuseAmbientTransaction(ctx, "Dispatch",
		"DISPATCHING and the provider child would not be committed before the outbound call "+
			"(AT-7), so an outer rollback would restore a durable ADMITTED row for a request the "+
			"provider had already served — which the reaper may then cancel"); err != nil {
		return err
	}
	if dec.Bypassed {
		// Mode DISABLED. No attempt exists, so there is no bookkeeping to do and
		// no state to leave inconsistent. The request key is still minted so the
		// caller's provider-idempotency plumbing is identical in both modes — a
		// code path that only exists when billing is on is one nobody has run.
		_, err := fn(ctx, ProviderRequestKey{Key: c.ids.NewUUID(), ChildSeq: -1})
		return err
	}
	if !dec.Proceed || dec.Attempt == nil {
		return fmt.Errorf("billingadmission: Dispatch called on a decision that did not admit")
	}

	a := dec.Attempt

	// S5. DISPATCHING plus the provider CHILD, in one transaction, before the
	// call.
	//
	// The child is committed here rather than after the provider replies, and that
	// is AT-7's own argument applied one level down: a crash between the call and a
	// later child write leaves core knowing the attempt was dispatched and holding
	// no record of WHICH provider was contacted or under what request identity —
	// so the finalizer has an attempt it must resolve and no handle to query.
	//
	// If this fails the provider has NOT been contacted, so the attempt is still
	// compensable, and compensating is right: proceeding without the durable
	// record is precisely the leak AT-7 exists to prevent.
	key, err := c.OpenProviderCall(ctx, a, plan)
	if err != nil {
		// NONE of these refusals may be answered by compensating. Every one of them
		// means a provider interaction is in flight or has already happened — another
		// caller won DISPATCHING, an unresolved child belongs to somebody else, the
		// interaction already resolved, or the attempt has moved past the point where
		// a call is lawful. Cancelling the hold in any of those cases releases money
		// for a request the provider is serving or has served, which is exactly the
		// revenue loss these refusals exist to prevent.
		//
		// ErrCompensationClaimed is in the list for a different reason and it is the
		// one that would otherwise cost money twice over: a claim means another worker
		// owns this attempt's compensation and may already have released its hold, so
		// the dispatcher's job is to stand down. Compensating instead would have it
		// issue irreversible money operations on an attempt it does not own,
		// duplicating work the claim-holder is in the middle of.
		if errors.Is(err, ErrAlreadyDispatching) ||
			errors.Is(err, ErrProviderCallInFlight) ||
			errors.Is(err, ErrProviderCallResolved) ||
			errors.Is(err, ErrProviderCallNotOpenable) ||
			errors.Is(err, billingattempt.ErrCompensationClaimed) {
			return err
		}
		// ErrBreakerRefusedProvider is RETURNED, not compensated here, and the
		// reasoning went round twice.
		//
		// An earlier version compensated it, on the argument that the breaker refused
		// before anything was issued so the hold is for a request that will never run.
		// Two things are wrong with doing it HERE:
		//
		//  1. DOUBLE COMPENSATION. Every producer now discharges its own reservation
		//     in a deferred lattice and calls AbandonBeforeDispatch when the provider
		//     was not reached. Compensating inside Dispatch cancels dec.Limit as well,
		//     so the reservation is cancelled twice and the attempt compensated twice.
		//  2. IT IS NOT TRUE FOR A FALLBACK. The sentinel proves the FALLBACK was not
		//     contacted; it says nothing about the primary, which by definition already
		//     ran. Compensating the attempt there would release a hold for a request a
		//     provider had already served — the AT-8 leak, arriving through a
		//     well-intentioned cleanup.
		//
		// So compensation stays with the producer, which is the only layer that knows
		// whether ANY provider was reached — and AbandonBeforeDispatch refuses past the
		// dispatch boundary anyway, so the fallback case is safe by construction.
		if errors.Is(err, ErrBreakerRefusedProvider) {
			return err
		}
		// A genuine write failure. The provider has NOT been contacted, so the
		// attempt is still compensable — and compensating is right, because
		// proceeding without the durable record is the leak AT-7 exists to prevent.
		c.compensate(ctx, a, dec.Limit, fmt.Sprintf("could not open the provider call: %v", err))
		return fmt.Errorf("billingadmission: open provider call: %w", err)
	}

	// S6.
	contact, callErr := fn(ctx, key)
	// Persist terminal evidence independently of client delivery. The provider
	// may have completed while the client disconnected; losing this write would
	// strand a known outcome as UNCERTAIN until reconciliation.
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancelPersist()
	if callErr != nil {
		// AT-8: no cancellation path exists past DISPATCHING. The hold stays and
		// the outcome becomes a question for evidence. The child is marked FAILED
		// rather than deleted — AT-14 makes a failed provider's cost platform loss,
		// so the record is evidence.
		if failErr := c.CloseProviderCallFailed(persistCtx, a, key, callErr); failErr != nil {
			c.log.Error().Err(failErr).
				Str("execution_id", a.ExecutionID.String()).
				Msg("could not record the provider failure on its child record")
		}
		if strandErr := c.StrandAfterDispatch(persistCtx, a, fmt.Sprintf("provider call failed: %v", callErr)); strandErr != nil {
			c.log.Error().Err(strandErr).
				Str("execution_id", a.ExecutionID.String()).
				Msg("could not strand after a failed provider call; the reaper will pick it up from stale_after")
		}
		return callErr
	}

	// S7.
	if err := c.MarkProviderAccepted(persistCtx, a, key, contact); err != nil {
		// Crash point K15: the provider succeeded and core could not persist the
		// fact. Stranding is the honest record — the finalizer re-derives from the
		// child that was committed BEFORE the call, and the hold must not be
		// released in the meantime.
		if strandErr := c.StrandAfterDispatch(persistCtx, a, fmt.Sprintf("could not record PROVIDER_ACCEPTED: %v", err)); strandErr != nil {
			c.log.Error().Err(strandErr).
				Str("execution_id", a.ExecutionID.String()).
				Msg("could not strand after a failed PROVIDER_ACCEPTED write")
		}
		return fmt.Errorf("billingadmission: record provider accepted: %w", err)
	}
	return nil
}

// AttemptOf returns the attempt a decision admitted, or nil when billing is
// DISABLED. C1's settlement call site uses it so a handler never has to reach
// into Decision and reason about which fields are populated together.
func AttemptOf(dec Decision) *billingattempt.Attempt {
	if dec.Bypassed {
		return nil
	}
	return dec.Attempt
}
