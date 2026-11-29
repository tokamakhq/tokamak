package billing

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// B4b's admission decision and the persisted request that has to agree with it.
//
// Both are pure functions over facts read under the wallet lock, which is why they
// are testable here rather than only against a database — and both were the subject
// of a pre-merge finding, so each test below names the shape it exists to refuse.

// refundableFixture is a purchase in the state a refund is admissible from: $25
// credited, untouched, with a charge bound.
func refundableFixture() RefundAdmission {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	refundable := now.Add(time.Hour)
	principal := money.MustParse("25.00")
	dep := Deposit{
		DepositID:          "11111111-1111-1111-1111-111111111111",
		PaymentStatus:      PaymentSucceeded,
		CreditedPrincipal:  principal,
		ReversibleExposure: principal,
		ProviderChargeID:   "ch_admission",
		ProviderPaymentID:  "pi_admission",
		Quote: FeeQuote{
			Currency: "USD", PrincipalMinor: 2500, FeeMinor: 138, GrossMinor: 2638,
			PrincipalAmount: principal,
		},
	}
	lot := Grant{
		GrantID:         "22222222-2222-2222-2222-222222222222",
		Kind:            GrantPurchased,
		SourceKey:       dep.DepositID,
		Original:        principal,
		Remaining:       principal,
		RefundableUntil: &refundable,
		CreatedAt:       now.Add(-time.Minute),
	}
	return RefundAdmission{
		Deposit:              dep,
		Lot:                  lot,
		RequestedAmount:      principal,
		RequestedAmountMinor: 2500,
		Now:                  now,
	}
}

func hasCondition(conditions []string, want string) bool {
	for _, c := range conditions {
		if c == want {
			return true
		}
	}
	return false
}

// TestTheRefundableFixtureIsAdmissible is the control. Without it, every assertion
// below could be passing because the fixture is broken rather than because the
// condition under test fired.
func TestTheRefundableFixtureIsAdmissible(t *testing.T) {
	if got := CheckRefundAdmission(refundableFixture()); len(got) > 0 {
		t.Fatalf("the fixture must be refundable, refused with %v", got)
	}
}

// TestRefundAdmissionAccumulatesEveryCondition is the regression test for the
// no-charge SHORT-CIRCUIT.
//
// `B4b_deposit_has_charge` used to be checked in the application layer, before the
// reservation, and returned on its own. That made it the one refund condition which
// could never be reported beside another — so an admin whose deposit was
// unreconciled AND whose wallet was frozen AND which had outstanding debt was told
// about the charge, fixed nothing (only an operator can), and asked again. LG-22's
// "name every failed condition" exists precisely so a support exchange is one round
// trip; a condition evaluated somewhere else is a condition outside that guarantee.
func TestRefundAdmissionAccumulatesEveryCondition(t *testing.T) {
	a := refundableFixture()
	a.Deposit.ProviderChargeID = ""             // the one that used to short-circuit
	a.WalletFrozen = true                       // R6
	a.OutstandingDebt = money.MustParse("5.00") // R7
	a.ActiveAuthorizationHolds = money.MustParse("1.00")
	a.Deposit.DebtRepaidAmount = money.MustParse("2.00") // R8

	got := CheckRefundAdmission(a)
	for _, want := range []string{
		billingcontract.RefundR3NoActiveHolds,
		billingcontract.RefundR6NotFrozen,
		billingcontract.RefundR7NoDebt,
		billingcontract.RefundR8NoDebtRepayment,
		RefundB4bDepositHasCharge,
	} {
		if !hasCondition(got, want) {
			t.Errorf("the refusal must name %s; it named %v", want, got)
		}
	}
	if len(got) < 5 {
		t.Fatalf("expected every simultaneous failure, got %v", got)
	}
}

// TestRefundAdmissionDepositConditions walks the deposit-level narrowings one at a
// time, because each of them is the whole reason a differently-shaped purchase is
// refused.
func TestRefundAdmissionDepositConditions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*RefundAdmission)
		want   string
	}{
		{
			name:   "never credited",
			mutate: func(a *RefundAdmission) { a.Deposit.CreditedPrincipal = 0; a.Deposit.ReversibleExposure = 0 },
			want:   RefundB4bDepositCredited,
		},
		{
			name:   "partly reversed already",
			mutate: func(a *RefundAdmission) { a.Deposit.ReversibleExposure = money.MustParse("10.00") },
			want:   RefundB4bDepositNotReversed,
		},
		{
			name:   "the request is not the quoted principal",
			mutate: func(a *RefundAdmission) { a.RequestedAmountMinor = 2638 },
			want:   RefundB4bAmountEqualsQuote,
		},
		{
			name:   "no charge bound",
			mutate: func(a *RefundAdmission) { a.Deposit.ProviderChargeID = "" },
			want:   RefundB4bDepositHasCharge,
		},
		{
			name:   "a blank charge is not a charge",
			mutate: func(a *RefundAdmission) { a.Deposit.ProviderChargeID = "   " },
			want:   RefundB4bDepositHasCharge,
		},
		{
			name:   "the lot belongs to another deposit",
			mutate: func(a *RefundAdmission) { a.Lot.SourceKey = "someone-else" },
			want:   RefundB4bGrantBelongsDeposit,
		},
		{
			name:   "the lot is not a purchase",
			mutate: func(a *RefundAdmission) { a.Lot.Kind = GrantPromotional },
			want:   RefundB4bGrantBelongsDeposit,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := refundableFixture()
			tc.mutate(&a)
			if got := CheckRefundAdmission(a); !hasCondition(got, tc.want) {
				t.Fatalf("expected %s, got %v", tc.want, got)
			}
		})
	}
}

// TestCheckRefundDepositConditionsStandsAlone pins the no-lot path's answer.
//
// A deposit that never credited created no purchased lot, so the reservation cannot
// evaluate R0–R8 at all — but it can still evaluate everything about the DEPOSIT,
// and the earlier version answered that path with two hand-written codes instead.
// The charge condition is the actionable one there (that deposit needs reconciling,
// not refunding), and it was the one dropped.
func TestCheckRefundDepositConditionsStandsAlone(t *testing.T) {
	a := refundableFixture()
	a.Deposit.CreditedPrincipal = 0
	a.Deposit.ReversibleExposure = 0
	a.Deposit.ProviderChargeID = ""

	got := CheckRefundDepositConditions(a.Deposit, a.RequestedAmount, a.RequestedAmountMinor)
	for _, want := range []string{RefundB4bDepositCredited, RefundB4bDepositHasCharge} {
		if !hasCondition(got, want) {
			t.Errorf("expected %s among %v", want, got)
		}
	}
}

// ── the persisted provider request ──────────────────────────────────────────

func refundRequestFixture(dep Deposit) RefundPaymentInput {
	return RefundPaymentInput{
		RefundOrderID:   "33333333-3333-3333-3333-333333333333",
		DepositID:       dep.DepositID,
		ChargeID:        dep.ProviderChargeID,
		PaymentIntentID: dep.ProviderPaymentID,
		AmountMinor:     dep.Quote.PrincipalMinor,
		Currency:        dep.Quote.Currency,
		Reason:          RefundReasonRequestedByCustomer,
		IdempotencyKey:  RefundIdempotencyKey("33333333-3333-3333-3333-333333333333"),
	}
}

func bindingFor(dep Deposit, in RefundPaymentInput) RefundRequestBinding {
	return RefundRequestBinding{
		RefundOrderID: in.RefundOrderID,
		DepositID:     dep.DepositID,
		AmountMinor:   dep.Quote.PrincipalMinor,
		Currency:      dep.Quote.Currency,
		// The reason is a CONSTANT rather than a field taken from the request: there is
		// exactly one this service ever sends, and the point of binding it is that a
		// caller cannot choose another.
		Reason:         RefundReasonRequestedByCustomer,
		IdempotencyKey: RefundIdempotencyKey(in.RefundOrderID),
	}
}

// TestDecodeRefundRequestAcceptsTheHonestBody is the control for the refusals
// below.
func TestDecodeRefundRequestAcceptsTheHonestBody(t *testing.T) {
	dep := refundableFixture().Deposit
	in := refundRequestFixture(dep)
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	got, derr := DecodeRefundRequest(body, bindingFor(dep, in))
	if derr != nil {
		t.Fatalf("an honest body must decode: %v", derr)
	}
	if aerr := got.AgreesWithDeposit(dep); aerr != nil {
		t.Fatalf("an honest body must agree with its deposit: %v", aerr)
	}
}

// TestDecodeRefundRequestRefusesEveryDrift is the pre-merge finding in test form.
//
// The stored `provider_request` used to be checked for exactly two things: that it
// was valid JSON, and (on re-drive only) that its idempotency key matched the row's.
// Neither notices the failure that costs money — a body that would ask the provider
// to move a different amount, or to move it against a different charge, than the row
// the ledger reconciles against. Both movements are then individually well-formed
// and mutually inconsistent, and the discrepancy surfaces after the money has left.
//
// `gross instead of principal` is the case worth naming twice: it is one field of
// the same quote, it is the number Stripe charged, and refunding it hands back the
// platform fee (plan D4 / LG-27) on top of the credit.
func TestDecodeRefundRequestRefusesEveryDrift(t *testing.T) {
	dep := refundableFixture().Deposit
	cases := []struct {
		name   string
		mutate func(*RefundPaymentInput)
		want   string
	}{
		{
			name:   "the gross instead of the principal",
			mutate: func(in *RefundPaymentInput) { in.AmountMinor = dep.Quote.GrossMinor },
			want:   "amount",
		},
		{
			name:   "an amount from nowhere",
			mutate: func(in *RefundPaymentInput) { in.AmountMinor = 2638 },
			want:   "amount",
		},
		{
			name:   "another deposit",
			mutate: func(in *RefundPaymentInput) { in.DepositID = "44444444-4444-4444-4444-444444444444" },
			want:   "deposit",
		},
		{
			name:   "another order",
			mutate: func(in *RefundPaymentInput) { in.RefundOrderID = "55555555-5555-5555-5555-555555555555" },
			want:   "refund order",
		},
		{
			name:   "a drifting currency",
			mutate: func(in *RefundPaymentInput) { in.Currency = "EUR" },
			want:   "currency",
		},
		{
			name:   "a key the row does not record",
			mutate: func(in *RefundPaymentInput) { in.IdempotencyKey = "refund:someone-else:v1" },
			want:   "idempotency key",
		},
		{
			// The one field whose damage is not financial. `fraudulent` makes the
			// provider add the card to its block lists — a decision about a PERSON — so
			// a body carrying it would refund the right amount to the right charge and
			// quietly stop the customer paying with that card again.
			name:   "the provider reason that blocks a card",
			mutate: func(in *RefundPaymentInput) { in.Reason = "fraudulent" },
			want:   "provider reason",
		},
		{
			name:   "no provider reason at all",
			mutate: func(in *RefundPaymentInput) { in.Reason = "" },
			want:   "provider reason",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := refundRequestFixture(dep)
			want := bindingFor(dep, in)
			tc.mutate(&in)
			body, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			_, derr := DecodeRefundRequest(body, want)
			if derr == nil {
				t.Fatalf("a body naming a different %s must be refused", tc.want)
			}
			if !strings.Contains(derr.Error(), tc.want) {
				t.Fatalf("the refusal should name the %s, got %v", tc.want, derr)
			}
		})
	}
}

// TestDecodeRefundRequestRefusesAnAbsentBody: an order with no persisted request
// cannot be re-driven at all, and rebuilding one would present the provider a key
// it remembers with a body it never saw.
func TestDecodeRefundRequestRefusesAnAbsentBody(t *testing.T) {
	want := RefundRequestBinding{RefundOrderID: "66666666-6666-6666-6666-666666666666"}
	if _, err := DecodeRefundRequest(nil, want); err == nil {
		t.Fatal("an absent provider request must be refused")
	}
	if _, err := DecodeRefundRequest([]byte("{not json"), want); err == nil {
		t.Fatal("an unparseable provider request must be refused")
	}
}

// TestAgreesWithDepositRefusesTheWrongProviderObjects is the cross-deposit shape:
// deposit A's order carrying deposit B's charge. Every other check passes — the
// amount is A's quote, the key is A's order — the provider moves money on B's
// payment, and the `refund_debit` lands on A's lot.
func TestAgreesWithDepositRefusesTheWrongProviderObjects(t *testing.T) {
	dep := refundableFixture().Deposit
	other := dep
	other.DepositID = "77777777-7777-7777-7777-777777777777"
	other.ProviderChargeID = "ch_somebody_else"
	other.ProviderPaymentID = "pi_somebody_else"

	in := refundRequestFixture(dep)
	in.ChargeID = other.ProviderChargeID
	if err := in.AgreesWithDeposit(dep); err == nil {
		t.Fatal("a body naming another deposit's charge must be refused")
	} else if !strings.Contains(err.Error(), "charge") {
		t.Fatalf("the refusal should name the charge, got %v", err)
	}

	in = refundRequestFixture(dep)
	in.PaymentIntentID = other.ProviderPaymentID
	if err := in.AgreesWithDeposit(dep); err == nil {
		t.Fatal("a body naming another deposit's payment intent must be refused")
	}

	in = refundRequestFixture(dep)
	in.ChargeID = ""
	if err := in.AgreesWithDeposit(dep); err == nil {
		t.Fatal("a body naming no charge at all must be refused")
	}

	// And a deposit with no charge cannot carry a request even when the body agrees
	// with it, because crash recovery would have nothing to re-read.
	chargeless := dep
	chargeless.ProviderChargeID = ""
	blank := refundRequestFixture(chargeless)
	if err := blank.AgreesWithDeposit(chargeless); err == nil {
		t.Fatal("a chargeless deposit must not carry a refund request")
	}
}

// ── the provider refund's own vocabulary ────────────────────────────────────

// TestProviderRefundStatusPredicates pins the DEFAULT that BLOCKER-1's fix rests
// on: an unmapped state is treated as still in flight, because "I do not know
// what this means" must never license creating a second refund.
//
// The predicates read the MAPPED state (MP-7); the raw provider word beside it
// is never compared, so a refund whose adapter mapped nothing is in flight
// whatever word it carries — including one that SPELLS "succeeded".
func TestProviderRefundStatusPredicates(t *testing.T) {
	cases := []struct {
		state               RefundState
		succeeded, terminal bool
	}{
		{RefundSucceeded, true, true},
		{RefundFailed, false, true},
		{RefundCanceled, false, true},
		{RefundPending, false, false},
		{"", false, false},
		{RefundState("a_state_from_the_future"), false, false},
	}
	for _, tc := range cases {
		r := ProviderRefund{Status: "succeeded", State: tc.state}
		if got := r.SucceededStatus(); got != tc.succeeded {
			t.Errorf("SucceededStatus(state %q) = %v, want %v", tc.state, got, tc.succeeded)
		}
		if got := r.TerminalStatus(); got != tc.terminal {
			t.Errorf("TerminalStatus(state %q) = %v, want %v", tc.state, got, tc.terminal)
		}
	}
	// The raw word alone decides nothing: an unmapped "succeeded" is in flight.
	if r := (ProviderRefund{Status: "succeeded"}); r.SucceededStatus() || r.TerminalStatus() {
		t.Fatal("a refund whose adapter mapped no state must read as in flight, whatever its raw word")
	}
}

// TestNamesRefundOrder pins the tag lookup, including the two ways it must answer
// no: an untagged refund and a tag for a different order.
func TestNamesRefundOrder(t *testing.T) {
	const order = "88888888-8888-8888-8888-888888888888"
	tagged := ProviderRefund{Metadata: map[string]string{RefundOrderMetadataKey: order}}
	if !tagged.NamesRefundOrder(order) {
		t.Error("a refund tagged with the order must name it")
	}
	if tagged.NamesRefundOrder("another-order") {
		t.Error("a tag for another order must not match")
	}
	if (ProviderRefund{}).NamesRefundOrder(order) {
		t.Error("an untagged refund must not match")
	}
	if tagged.NamesRefundOrder("") {
		t.Error("an empty order id must never match")
	}
}
