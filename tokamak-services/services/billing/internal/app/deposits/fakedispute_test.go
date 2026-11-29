package deposits_test

import (
	"net/http"
	"strings"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// The fake provider's dispute and refund half (B4a).
//
// Same principle as fakestripe_test.go: it models the EXACT shapes this service
// reads and nothing else, and every behaviour it implements is a claim about the
// real API that a test depends on.
//
// Four claims live here:
//
//  1. a dispute's `charge` is EXPANDABLE, and the charge object carries OUR
//     metadata — inherited from `payment_intent_data.metadata` at session
//     creation. That inheritance is the only reason a dispute can name its
//     deposit at all, since a dispute object of ours carries no metadata.
//  2. a dispute's STATUS moves after the event that announced it. The fake can
//     put a dispute in one status, hand out an event, and then move it — which is
//     how the "the payload is stale, the re-read decides" property gets tested.
//  3. a charge carries `amount_refunded`, `refunded`, `disputed` and a `refunds`
//     LIST with `has_more`. The list is what the ledger keys its reversals on, and
//     `has_more` is what makes a truncated list refusable.
//  4. `GET /v1/disputes?charge=…` is the ONLY way from a charge to its disputes.
//     Stripe puts no dispute list on a charge object, which is exactly why the B3
//     gate relaxation needs the query.

type fakeDispute struct {
	ID            string
	ChargeID      string
	IntentID      string
	Status        string
	Reason        string
	AmountMinor   int64
	Currency      string
	Livemode      bool
	Created       int64
	EvidenceDueBy int64
	// Metadata overrides the charge's metadata for this dispute's expanded charge.
	// It exists so a test can plant a FOREIGN charge — one carrying no deposit id
	// of ours, or somebody else's — without inventing a whole session.
	Metadata map[string]string
}

type fakeRefund struct {
	ID          string
	ChargeID    string
	AmountMinor int64
	Currency    string
	Status      string
	Created     int64
	// Metadata is what a refund CREATED THROUGH THE API carries, and it is the
	// fifth claim this file makes about the real provider: a refund object returns
	// the metadata it was created with, on every read of it. B4b's crash recovery
	// reads our own order tag back out of it, so a fake that dropped the field
	// would make the recovery untestable — and a dashboard refund, which nothing of
	// ours created, legitimately has none.
	Metadata map[string]string
}

// ── controls ────────────────────────────────────────────────────────────────

// openDispute opens a chargeback against a paid session.
//
// `amountMinor` is what the provider withdraws, which in production is the GROSS
// charge — principal plus our fee — and the tests pass exactly that, because the
// difference between it and the credited principal is the platform-loss split the
// reversal planner exists to make.
func (f *fakeStripe) openDispute(sessionID, disputeID, status string, amountMinor int64) *fakeDispute {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil {
		f.t.Fatalf("fake stripe: no session %s", sessionID)
	}
	if s.ChargeID == "" {
		f.t.Fatalf("fake stripe: session %s has no charge to dispute", sessionID)
	}
	s.Disputed = true
	d := &fakeDispute{
		ID:            disputeID,
		ChargeID:      s.ChargeID,
		IntentID:      s.PaymentIntentID,
		Status:        status,
		Reason:        "fraudulent",
		AmountMinor:   amountMinor,
		Currency:      strings.ToUpper(s.Currency),
		Livemode:      s.Livemode,
		Created:       time.Now().Unix(),
		EvidenceDueBy: time.Now().Add(14 * 24 * time.Hour).Unix(),
	}
	f.disputes[disputeID] = d
	f.disputesByCharge[s.ChargeID] = append(f.disputesByCharge[s.ChargeID], disputeID)
	return d
}

// plantForeignDispute models a dispute on a charge this service has never seen:
// another product on the same Stripe account, or a webhook secret paired with an
// API key from a different account.
//
// It is the shape B4a treats as a page rather than as routine, because a
// withdrawal we cannot attribute is either somebody else's product or a hole in
// our own provenance — and the second one does not fix itself.
func (f *fakeStripe) plantForeignDispute(disputeID, chargeID string, amountMinor int64, metadata map[string]string) *fakeDispute {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := &fakeDispute{
		ID:          disputeID,
		ChargeID:    chargeID,
		Status:      "needs_response",
		Reason:      "fraudulent",
		AmountMinor: amountMinor,
		Currency:    "USD",
		Created:     time.Now().Unix(),
		Metadata:    metadata,
	}
	f.disputes[disputeID] = d
	f.disputesByCharge[chargeID] = append(f.disputesByCharge[chargeID], disputeID)
	return d
}

// setDisputeStatus moves a dispute the way the provider would, WITHOUT emitting
// an event.
//
// The separation is the point: it is how a test builds a payload that was true
// once and is not true now, which is the exact staleness the unconditional
// re-read exists to defend against.
func (f *fakeStripe) setDisputeStatus(disputeID, status string) *fakeDispute {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.disputes[disputeID]
	if d == nil {
		f.t.Fatalf("fake stripe: no dispute %s", disputeID)
	}
	d.Status = status
	if status == "won" {
		// A won dispute reinstates the funds at the provider. The charge stops
		// being disputed, which is what a later re-read of the session sees.
		if s := f.sessionsByCharge[d.ChargeID]; s != nil {
			s.Disputed = false
		}
	}
	return d
}

// refundCharge refunds a paid session's charge the way a dashboard refund does:
// the SESSION's `payment_status` stays `paid` and only the charge changes.
func (f *fakeStripe) refundCharge(sessionID, refundID string, amountMinor int64, status string) *fakeRefund {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil || s.ChargeID == "" {
		f.t.Fatalf("fake stripe: session %s has no charge to refund", sessionID)
	}
	if status == "succeeded" {
		s.AmountRefunded += amountMinor
	}
	r := &fakeRefund{
		ID: refundID, ChargeID: s.ChargeID, AmountMinor: amountMinor,
		Currency: strings.ToUpper(s.Currency), Status: status, Created: time.Now().Unix(),
	}
	f.refundsByCharge[s.ChargeID] = append(f.refundsByCharge[s.ChargeID], r)
	return r
}

// dropRefundsOnCharge forgets every refund object the fake holds against a charge.
//
// It exists so a test can put the charge into a state the create path cannot
// produce — a single refund with the wrong shape — without the fake's own
// successful create sitting beside it and answering the question first.
func (f *fakeStripe) dropRefundsOnCharge(chargeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.refundsByCharge[chargeID] {
		if r.Status == "succeeded" {
			if s := f.sessionsByCharge[chargeID]; s != nil {
				s.AmountRefunded -= r.AmountMinor
			}
		}
	}
	delete(f.refundsByCharge, chargeID)
}

// plantTaggedRefund registers a refund carrying OUR order tag, at any amount and
// any status.
//
// It is how a test reaches the two shapes the recovery has to treat as evidence
// rather than as arithmetic: a refund the provider made from our own request (so
// the tag is ours) whose AMOUNT disagrees with the order, and a second refund
// wearing one order's tag. Neither is producible through the create path, which is
// exactly why the fake has to be able to plant them.
func (f *fakeStripe) plantTaggedRefund(
	sessionID, refundID, orderID string, amountMinor int64, status string,
) *fakeRefund {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil || s.ChargeID == "" {
		f.t.Fatalf("fake stripe: session %s has no charge to refund", sessionID)
	}
	if status == "succeeded" {
		s.AmountRefunded += amountMinor
	}
	r := &fakeRefund{
		ID: refundID, ChargeID: s.ChargeID, AmountMinor: amountMinor,
		Currency: strings.ToUpper(s.Currency), Status: status, Created: time.Now().Unix(),
		Metadata: map[string]string{billing.RefundOrderMetadataKey: orderID},
	}
	f.refundsByCharge[s.ChargeID] = append(f.refundsByCharge[s.ChargeID], r)
	return r
}

// failRefundEnumeration makes the refund list endpoint fail, which is the only
// way a charge's refunds can now be un-enumerable: the bridge pages through them,
// so a partial answer is an ERROR rather than a short list. The service must
// refuse rather than reverse what it managed to see.
func (f *fakeStripe) failRefundEnumeration(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failRefundList = v
}

// plantOrphanRefund registers a refund against a charge no session of ours owns.
//
// It is how a test reaches the shape the PROVIDER itself cannot place: the read
// answers with a refund carrying neither a charge of ours nor a payment intent,
// which is the only state where "we cannot attribute this" is the provider's answer
// rather than the payload's.
func (f *fakeStripe) plantOrphanRefund(refundID, chargeID string, amountMinor int64) *fakeRefund {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := &fakeRefund{
		ID: refundID, ChargeID: chargeID, AmountMinor: amountMinor,
		Currency: "USD", Status: "succeeded", Created: time.Now().Unix(),
	}
	f.refundsByCharge[chargeID] = append(f.refundsByCharge[chargeID], r)
	return r
}

// failRefundEnumerationAfter makes the enumeration succeed for `pages` pages and
// then fail, which is how a test reaches a partial snapshot.
func (f *fakeStripe) failRefundEnumerationAfter(pages int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failRefundListAfter = pages
	f.refundLists = 0
}

// refundPagesServed is how many refund list pages the fake has answered. A test
// asserts on it to prove the enumeration actually PAGED rather than reading one
// page and stopping.
func (f *fakeStripe) refundPagesServed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refundLists
}

// hideRefundCharge makes the provider's own refund object omit its charge, which
// is the state that forces attribution through the payment intent.
func (f *fakeStripe) hideRefundCharge(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refundHidesCharge = v
}

// hideRefundMetadata strips OUR order tag from every refund the fake reports.
//
// It is how a test reaches the one genuinely undecidable shape: a refund on our
// charge, for our exact amount, still in flight, with nothing saying whose it is.
// The recovery must neither create beside it nor bind to it.
func (f *fakeStripe) hideRefundMetadata(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refundHidesMetadata = v
}

// refundMetadata renders a refund's metadata, honouring the hide control. Called
// with f.mu held.
func (f *fakeStripe) refundMetadata(r *fakeRefund) map[string]string {
	if f.refundHidesMetadata || len(r.Metadata) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(r.Metadata))
	for k, v := range r.Metadata {
		out[k] = v
	}
	return out
}

// refundObjectsOnCharge counts the refund OBJECTS the provider holds against a
// charge, at any status.
//
// It is the assertion "exactly one refund was created", and it is deliberately
// stronger than counting ledger effects: a second provider refund that has not
// settled yet writes no effect at all, so an effect count of one is consistent with
// two refunds on their way to the customer's bank.
func (f *fakeStripe) refundObjectsOnCharge(chargeID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.refundsByCharge[chargeID])
}

// failPendingRefund moves a pending refund to `failed` the way a returned ACH
// does, WITHOUT booking any money — which is the whole point: a failed refund
// moved nothing, so the reservation must come back.
func (f *fakeStripe) failPendingRefund(refundID string) *fakeRefund {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rs := range f.refundsByCharge {
		for _, r := range rs {
			if r.ID == refundID {
				r.Status = "failed"
				return r
			}
		}
	}
	f.t.Fatalf("fake stripe: no refund %s to fail", refundID)
	return nil
}

func (f *fakeStripe) failDisputeReads(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failDisputeRead = v
}

// ── handlers ────────────────────────────────────────────────────────────────

func (f *fakeStripe) readDispute(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disputeReads++
	if f.failDisputeRead {
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake was asked to fail dispute reads")
		return
	}
	d := f.disputes[id]
	if d == nil {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing",
			"no such dispute: "+id)
		return
	}
	writeJSON(w, f.disputeJSON(d))
}

func (f *fakeStripe) listDisputes(w http.ResponseWriter, chargeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disputeLists++
	data := []any{}
	for _, id := range f.disputesByCharge[chargeID] {
		if d := f.disputes[id]; d != nil {
			data = append(data, f.disputeJSON(d))
		}
	}
	writeJSON(w, map[string]any{
		"object": "list", "url": "/v1/disputes", "has_more": false, "data": data,
	})
}

// listRefunds is the endpoint the bridge enumerates through, and the reason the
// charge's own embedded refund list is ignored: a charge object carries one page,
// so a charge refunded many times reports a truncated list that no number of
// re-reads can complete.
//
// It serves ONE REFUND PER PAGE, deliberately. A fake that answered every request
// with the whole list would let a regression back to reading the charge's embedded
// page pass any test with two refunds on it — the pagination would never be
// exercised, which is precisely the property the enumeration exists for. One per
// page means every multi-refund test walks the cursor.
//
// `failRefundList` is how a test reaches the un-enumerable case. It replaces the
// old `has_more` flag, which could only ever describe a state the bridge no longer
// reads.
func (f *fakeStripe) listRefunds(w http.ResponseWriter, chargeID, startingAfter string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refundLists++
	if f.failRefundList ||
		(f.failRefundListAfter > 0 && f.refundLists > f.failRefundListAfter) {
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake was asked to fail refund enumeration")
		return
	}
	all := f.refundsByCharge[chargeID]
	from := 0
	if startingAfter != "" {
		for i, r := range all {
			if r.ID == startingAfter {
				from = i + 1
				break
			}
		}
	}
	data := []any{}
	if from < len(all) {
		r := all[from]
		data = append(data, map[string]any{
			"id": r.ID, "object": "refund", "amount": r.AmountMinor,
			"currency": strings.ToLower(r.Currency), "status": r.Status,
			"created": r.Created, "charge": r.ChargeID,
			// The METADATA travels on the enumeration, because this is the read B4b's
			// crash recovery uses and our own order tag is the evidence it looks for.
			"metadata": f.refundMetadata(r),
		})
	}
	writeJSON(w, map[string]any{
		"object": "list", "url": "/v1/refunds", "has_more": from+1 < len(all), "data": data,
	})
}

// readRefund answers a single refund by id, which is the only way to place a
// notification whose refund carries no charge.
func (f *fakeStripe) readRefund(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refundReads++
	if f.failRefundRead {
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake was asked to fail refund reads")
		return
	}
	for _, list := range f.refundsByCharge {
		for _, r := range list {
			if r.ID != id {
				continue
			}
			out := map[string]any{
				"id": r.ID, "object": "refund", "amount": r.AmountMinor,
				"currency": strings.ToLower(r.Currency), "status": r.Status,
				"created": r.Created, "metadata": f.refundMetadata(r),
			}
			// The charge is EXPANDED here, because that object carries `livemode` and
			// the bridge reads the band from it.
			if s := f.sessionsByCharge[r.ChargeID]; s != nil && !f.refundHidesCharge {
				out["charge"] = f.chargeJSON(s, nil)
				out["payment_intent"] = s.PaymentIntentID
			} else if s != nil {
				// The shape a test uses to model a refund the provider itself reports
				// without a charge: only the intent is there to attribute through.
				out["payment_intent"] = s.PaymentIntentID
			}
			writeJSON(w, out)
			return
		}
	}
	f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing",
		"no such refund: "+id)
}

func (f *fakeStripe) readCharge(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chargeReads++
	s := f.sessionsByCharge[id]
	if s == nil {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing",
			"no such charge: "+id)
		return
	}
	writeJSON(w, f.chargeJSON(s, nil))
}

// disputeJSON renders a dispute with its charge EXPANDED, which is the shape the
// bridge asks for and the only one that carries our metadata.
func (f *fakeStripe) disputeJSON(d *fakeDispute) map[string]any {
	out := map[string]any{
		"id":       d.ID,
		"object":   "dispute",
		"status":   d.Status,
		"reason":   d.Reason,
		"amount":   d.AmountMinor,
		"currency": strings.ToLower(d.Currency),
		"livemode": d.Livemode,
		"created":  d.Created,
		"evidence_details": map[string]any{
			"due_by": d.EvidenceDueBy, "has_evidence": false, "past_due": false,
		},
	}
	if d.IntentID != "" {
		out["payment_intent"] = d.IntentID
	}
	if s := f.sessionsByCharge[d.ChargeID]; s != nil {
		out["charge"] = f.chargeJSON(s, d.Metadata)
	} else {
		// A charge we have no session for: a foreign object. It is rendered as a
		// bare id when there is no metadata to carry, and as a minimal object when
		// the test planted some — both are real Stripe shapes.
		if len(d.Metadata) == 0 {
			out["charge"] = d.ChargeID
		} else {
			out["charge"] = map[string]any{
				"id": d.ChargeID, "object": "charge", "created": d.Created, "metadata": d.Metadata,
				"amount": d.AmountMinor, "currency": strings.ToLower(d.Currency),
			}
		}
	}
	return out
}

// chargeJSON renders a charge.
//
// Its embedded `refunds` list is deliberately rendered TRUNCATED — one page,
// `has_more` true whenever any refund exists — because that is the shape the real
// API has and the bridge must not be reading it. A fake that served a complete
// embedded list would let a regression that went back to reading it pass.
func (f *fakeStripe) chargeJSON(s *fakeSession, metaOverride map[string]string) map[string]any {
	meta := s.Metadata
	if metaOverride != nil {
		meta = metaOverride
	}
	refunds := f.refundsByCharge[s.ChargeID]
	embedded := []any{}
	if len(refunds) > 0 {
		r := refunds[0]
		embedded = append(embedded, map[string]any{
			"id": r.ID, "object": "refund", "amount": r.AmountMinor,
			"currency": strings.ToLower(r.Currency), "status": r.Status,
			"created": r.Created, "charge": r.ChargeID,
			"metadata": f.refundMetadata(r),
		})
	}
	out := map[string]any{
		"id":              s.ChargeID,
		"object":          "charge",
		"amount":          s.AmountTotal,
		"amount_refunded": s.AmountRefunded,
		"refunded":        s.AmountRefunded >= s.AmountTotal && s.AmountTotal > 0,
		"disputed":        s.Disputed,
		"currency":        strings.ToLower(s.Currency),
		"livemode":        s.Livemode,
		"metadata":        meta,
		"payment_intent":  s.PaymentIntentID,
		"refunds": map[string]any{
			"object": "list", "url": "/v1/charges/" + s.ChargeID + "/refunds",
			"has_more": len(refunds) > 1, "data": embedded,
		},
	}
	if s.CustomerID != "" {
		out["customer"] = s.CustomerID
	}
	if s.BalanceTxnID != "" {
		out["balance_transaction"] = s.BalanceTxnID
	}
	return out
}

// ── event payloads ──────────────────────────────────────────────────────────

// disputeEvent builds one of the five dispute notifications.
//
// The payload's `status` is whatever the dispute had WHEN THE EVENT WAS BUILT,
// which is how a test produces a stale payload: build the event, move the
// dispute, then deliver.
func disputeEvent(eventID, eventType string, d *fakeDispute) []byte {
	obj := map[string]any{
		"id":       d.ID,
		"object":   "dispute",
		"status":   d.Status,
		"reason":   d.Reason,
		"amount":   d.AmountMinor,
		"currency": strings.ToLower(d.Currency),
		"livemode": d.Livemode,
		"created":  d.Created,
		// A BARE id, which is how a webhook payload usually carries it: the
		// expansion of a webhook's objects is configured in the Stripe dashboard,
		// not by us. So the payload cannot carry our metadata, and the re-read is
		// the only path to it.
		"charge": d.ChargeID,
	}
	if d.IntentID != "" {
		obj["payment_intent"] = d.IntentID
	}
	return eventEnvelope(eventID, eventType, d.Livemode, obj)
}

// chargeRefundedEvent is `charge.refunded`, whose data object is the CHARGE.
func chargeRefundedEvent(eventID string, s *fakeSession, livemode bool, metadata map[string]string) []byte {
	meta := s.Metadata
	if metadata != nil {
		meta = metadata
	}
	return eventEnvelope(eventID, "charge.refunded", livemode, map[string]any{
		"id":              s.ChargeID,
		"object":          "charge",
		"amount":          s.AmountTotal,
		"amount_refunded": s.AmountRefunded,
		"refunded":        s.AmountRefunded >= s.AmountTotal,
		"disputed":        s.Disputed,
		"currency":        strings.ToLower(s.Currency),
		"livemode":        livemode,
		"metadata":        meta,
		"payment_intent":  s.PaymentIntentID,
	})
}

// chargeRefundUpdatedEvent is `charge.refund.updated`, whose data object is the
// REFUND. It is what announces an asynchronous refund settling later.
func chargeRefundUpdatedEvent(eventID string, r *fakeRefund) []byte {
	return eventEnvelope(eventID, "charge.refund.updated", false, map[string]any{
		"id":       r.ID,
		"object":   "refund",
		"amount":   r.AmountMinor,
		"currency": strings.ToLower(r.Currency),
		"status":   r.Status,
		"charge":   r.ChargeID,
		"created":  r.Created,
	})
}

// refundUpdatedEventWithoutCharge is the same event with the refund's `charge`
// ABSENT, which is a shape Stripe's schema permits (the field is nullable) and the
// one the classification used to file as "nothing to do".
//
// `intentID` empty produces the object that names nothing at all — no charge, no
// payment intent — which must be refused rather than resolved by a guess.
func refundUpdatedEventWithoutCharge(eventID string, r *fakeRefund, intentID string) []byte {
	obj := map[string]any{
		"id":       r.ID,
		"object":   "refund",
		"amount":   r.AmountMinor,
		"currency": strings.ToLower(r.Currency),
		"status":   r.Status,
		"created":  r.Created,
	}
	if intentID != "" {
		obj["payment_intent"] = intentID
	}
	return eventEnvelope(eventID, "charge.refund.updated", false, obj)
}
