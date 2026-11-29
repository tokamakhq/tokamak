package deposits_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The fake's refund CREATE half (B4b). Split from fakestripe_test.go for the
// 800-line rule, on the seam the real provider draws: everything here is the one
// endpoint that moves money OUT, and its idempotency story mirrors the session
// create's — same key + same body replays the stored answer, same key + different
// body is the provider's idempotency error, and the ambiguous success (created,
// response lost) is a control because it is the case the persisted-key mechanism
// exists for.

// refundControls are the knobs and records, EMBEDDED into fakeStripe so every
// call site still reads them by promotion (`f.nextRefundCreateStatus`) while they
// live beside the handler that honours them.
//
// Each one models a real provider behaviour a test depends on:
//
//   - nextRefundCreateStatus: "succeeded" (default) or "pending" — an ACH return
//     is created pending and only later settles.
//   - failNextRefundCreate: one 500 before anything is stored.
//   - dropNextRefundCreateResponse: the refund IS created and keyed; the response
//     is lost. The ambiguous success the persisted key exists for.
//   - forceAlreadyRefunded: the provider's charge_already_refunded error, which
//     the gateway must surface as a RESULT, not an error.
//   - refundCreateOmitsCharge: the response expands no `charge`. A real shape —
//     what a response expands is not ours to control — and the one the verifier's
//     provenance and band comparisons used to skip themselves over.
//   - refundCreateLivemode: the created refund's charge in the LIVE band while
//     this process runs in test. The cross-band answer no settlement may act on.
//   - nextRefundCreateAmountMinor / nextRefundCreateCurrency: the provider
//     answering with money that is not what we asked for, which would bind a
//     movement of one figure to a `refund_debit` of another.
//   - refundHidesMetadata: OUR order tag stripped from every refund the fake
//     reports, which is how a test reaches the genuinely undecidable case.
//   - failRefundList / failRefundListAfter: the ENUMERATION failing outright or
//     mid-way. The bridge pages through refunds rather than reading the charge's
//     embedded list, so "I could not see all of them" is an error and not a short
//     answer — and a MID-enumeration failure is the dangerous one, because the
//     caller holds a partial list that looks like a list.
//   - failRefundRead: a single refund retrieve failing. The read a charge-less
//     notification depends on must be retryable, never a verdict.
//   - refundHidesCharge: the refund object whose `charge` the PROVIDER itself does
//     not fill in, which makes the payment intent the only route to the deposit.
type refundControls struct {
	refundCreates                map[string]*fakeRefundCreate
	refundSeq                    int
	refundCreateCalls            int
	nextRefundCreateStatus       string
	failNextRefundCreate         bool
	dropNextRefundCreateResponse bool
	forceAlreadyRefunded         bool
	refundCreateOmitsCharge      bool
	refundCreateLivemode         bool
	nextRefundCreateAmountMinor  int64
	nextRefundCreateCurrency     string
	refundHidesMetadata          bool
	failRefundList               bool
	failRefundListAfter          int
	failRefundRead               bool
	// failNextChargeRead makes ONE charge read fail, so a caller that reads the
	// provider outside its settlement transaction can be tested for what it does
	// on the retry.
	failNextChargeRead bool
	refundHidesCharge  bool
}

func (f *fakeStripe) createRefund(w http.ResponseWriter, key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refundCreateCalls++
	if key == "" {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "",
			"this fake requires an Idempotency-Key on refund creation")
		return
	}
	if f.failNextRefundCreate {
		f.failNextRefundCreate = false
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake failed the refund create before storing anything")
		return
	}
	if f.refundCreates == nil {
		f.refundCreates = map[string]*fakeRefundCreate{}
	}
	if prior, ok := f.refundCreates[key]; ok {
		if prior.body != body {
			f.stripeError(w, http.StatusBadRequest, "idempotency_error", "",
				"a refund with this Idempotency-Key was created with a different body")
			return
		}
		// The REPLAY. Same key, same bytes: the stored answer, verbatim — this is
		// what makes the byte-stable re-drive resolvable.
		writeJSON(w, f.refundJSON(prior.refund))
		return
	}

	vals, err := url.ParseQuery(body)
	if err != nil {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "", "unparseable body")
		return
	}
	chargeID := vals.Get("charge")
	if chargeID == "" {
		// The gateway prefers the charge; the intent path scans the session index,
		// because the fake keeps no intent index (nothing else needs one).
		intent := vals.Get("payment_intent")
		for _, s := range f.sessionsByID {
			if s.PaymentIntentID == intent {
				chargeID = s.ChargeID
				break
			}
		}
	}
	s := f.sessionsByCharge[chargeID]
	if s == nil {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing",
			"no charge "+chargeID)
		return
	}
	amount, aerr := strconv.ParseInt(vals.Get("amount"), 10, 64)
	if aerr != nil || amount <= 0 {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "",
			"a refund needs an explicit positive amount")
		return
	}
	if f.forceAlreadyRefunded || s.AmountRefunded >= s.AmountTotal {
		// Stripe's answer when the charge has nothing left to refund. NOT stored
		// under the key: Stripe does not record idempotent results for errors of
		// this class, and the saga's convergence path depends on being able to ask
		// again after adopting the existing refund.
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "charge_already_refunded",
			"the charge has already been refunded")
		return
	}

	status := f.nextRefundCreateStatus
	if status == "" {
		status = "succeeded"
	}
	f.nextRefundCreateStatus = ""
	// The provider answering with money that is not what we asked for. Applied to
	// the STORED object, so a re-read reports the same disagreement the create did —
	// which is what makes it a fact about the refund rather than a lie in one
	// response.
	booked := amount
	if f.nextRefundCreateAmountMinor != 0 {
		booked = f.nextRefundCreateAmountMinor
		f.nextRefundCreateAmountMinor = 0
	}
	currency := strings.ToUpper(s.Currency)
	if f.nextRefundCreateCurrency != "" {
		currency = strings.ToUpper(f.nextRefundCreateCurrency)
		f.nextRefundCreateCurrency = ""
	}
	f.refundSeq++
	r := &fakeRefund{
		ID:          fmt.Sprintf("re_b4b_%04d", f.refundSeq),
		ChargeID:    chargeID,
		AmountMinor: booked,
		Currency:    currency,
		Status:      status,
		Created:     time.Now().Unix(),
		// OUR OWN TAG, read back out of the request body rather than invented, because
		// the property under test is that the value we PUT in the create is the value
		// crash recovery finds later.
		Metadata: metadataFromForm(vals),
	}
	if status == "succeeded" {
		s.AmountRefunded += booked
	}
	f.refundsByCharge[chargeID] = append(f.refundsByCharge[chargeID], r)
	f.refundCreates[key] = &fakeRefundCreate{body: body, refund: r}

	if f.dropNextRefundCreateResponse {
		// The AMBIGUOUS SUCCESS: the refund exists, the money (if succeeded) has
		// moved, the key remembers it — and the caller learns nothing.
		f.dropNextRefundCreateResponse = false
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake created the refund and lost the response")
		return
	}
	writeJSON(w, f.refundJSON(r))
}

// settlePendingRefund moves a pending refund to succeeded and books its money,
// which is what `charge.refund.updated` reports in production.
func (f *fakeStripe) settlePendingRefund(refundID string) *fakeRefund {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rs := range f.refundsByCharge {
		for _, r := range rs {
			if r.ID != refundID {
				continue
			}
			if r.Status != "succeeded" {
				r.Status = "succeeded"
				if s := f.sessionsByCharge[r.ChargeID]; s != nil {
					s.AmountRefunded += r.AmountMinor
				}
			}
			return r
		}
	}
	f.t.Fatalf("fake stripe: no refund %s to settle", refundID)
	return nil
}

// refundCreateCount reports how many times the create endpoint was hit — the
// assertion behind "byte-stable re-drive means ONE create".
func (f *fakeStripe) refundCreateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refundCreateCalls
}

// evictRefundIdempotencyKey forgets a stored create, which is the ONE control this
// fake needed and did not have.
//
// Stripe keeps an idempotency record for about 24 hours. Every test in this suite
// runs inside that window, so every re-drive was answered by the provider's own
// replay — and a recovery path that would have created a SECOND refund outside the
// window passed anyway, because the key was still there to save it. Evicting the key
// is how a test reaches the state a slow incident reaches: the request is durable,
// the provider's memory of it is not, and re-presenting it is now an unconditional
// create.
func (f *fakeStripe) evictRefundIdempotencyKey(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.refundCreates[key]; !ok {
		f.t.Fatalf("fake stripe: no stored refund create under key %s to evict", key)
	}
	delete(f.refundCreates, key)
}

// setRefundCreateShape stages the next create's answer: whether it expands the
// charge, which band that charge claims, and what money it reports.
//
// One setter rather than five, because these are all "what the provider says back"
// and a test reads better naming the shape it wants than flipping four fields.
func (f *fakeStripe) setRefundCreateShape(
	omitCharge, livemode bool, amountMinor int64, currency string,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refundCreateOmitsCharge = omitCharge
	f.refundCreateLivemode = livemode
	f.nextRefundCreateAmountMinor = amountMinor
	f.nextRefundCreateCurrency = currency
}

// metadataFromForm lifts `metadata[k]=v` pairs out of the create's form body.
func metadataFromForm(vals url.Values) map[string]string {
	out := map[string]string{}
	for k := range vals {
		if strings.HasPrefix(k, "metadata[") && strings.HasSuffix(k, "]") {
			out[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = vals.Get(k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type fakeRefundCreate struct {
	body   string
	refund *fakeRefund
}

// refundJSON renders a refund the way the CREATE response does: with the charge
// expanded, because the gateway reads the band from it.
//
// `refundCreateOmitsCharge` renders it WITHOUT one, which is an equally real Stripe
// shape — what a response expands is a property of the API version and the request,
// not something we control — and it is the shape the verifier's provenance and band
// comparisons used to switch themselves off over.
func (f *fakeStripe) refundJSON(r *fakeRefund) map[string]any {
	out := map[string]any{
		"id": r.ID, "object": "refund", "amount": r.AmountMinor,
		"currency": strings.ToLower(r.Currency), "status": r.Status,
		"created": r.Created, "metadata": f.refundMetadata(r),
	}
	if f.refundCreateOmitsCharge {
		f.refundCreateOmitsCharge = false
		return out
	}
	if s := f.sessionsByCharge[r.ChargeID]; s != nil {
		out["charge"] = map[string]any{
			"id": r.ChargeID, "object": "charge", "created": r.Created, "livemode": f.refundCreateLivemode,
		}
		out["payment_intent"] = map[string]any{"id": s.PaymentIntentID, "object": "payment_intent"}
	}
	return out
}
