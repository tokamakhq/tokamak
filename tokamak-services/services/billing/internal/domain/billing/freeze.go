package billing

import (
	"net/http"
	"time"

	"tokamak/contract/billingcontract"
)

// The freeze, and the several things that can hold it at once (plan §4.7, §5
// row B4a; AZ-32/AZ-34).
//
// # What was wrong with a reason string
//
// B2 modelled the freeze as `wallets.frozen_at` plus a `frozen_reason` of the
// form `dispute <id>`, and the won-dispute path cleared it when the reason
// matched its own dispute. That is correct for one dispute and silently wrong
// for two:
//
//	dispute A opens  → frozen, reason = "dispute A"
//	dispute B opens  → already frozen, so B's freeze is a NO-OP and nothing
//	                   anywhere records that B is also holding the wallet
//	dispute A is WON → the reason matches, the freeze is cleared, and the wallet
//	                   admits traffic while B is still live at Stripe
//
// The B2 review caught the neighbouring version of this (clearing a freeze the
// dispute did not own) and fixed it with the reason comparison, which is the
// strongest thing a single string can do. It cannot express a SET.
//
// # The model
//
// A freeze is now DERIVED: the wallet is frozen exactly while at least one hold
// is active. `frozen_at` and `frozen_reason` remain as the materialized view of
// that set — one lock-held read on the admission path instead of a join — with
// the reason naming the oldest active hold.
//
// Holds are ROWS, not a counter, and they are history rather than mutable state:
//
//   - a counter cannot answer the two questions an operator actually has (who is
//     holding this wallet, and since when), and an integer that can be
//     double-decremented is the same over-clearing bug in a smaller box;
//   - `released_at` is write-once, so re-acquiring is a NEW row. An inquiry that
//     closes and escalates months later takes a fresh hold with its own
//     timeline, and the release history of the first one survives.
//
// # What debt has to do with it (nothing)
//
// B2's unfreeze additionally required `outstanding_debt = 0`. That conjunct is
// dropped here, and deliberately:
//
//   - it is not needed. Plan §4.7 gives debt its own gate — `debt > 0` refuses
//     paid AND free admission with a 402 — and LG-22 R7 blocks refunds while any
//     debt is outstanding. Keeping the freeze on for debt duplicates both.
//   - it is harmful. A LOST dispute leaves debt by design (LG-5), so the
//     conjunct made every lost dispute a PERMANENT freeze: deposits are allowed
//     while frozen precisely so they can repay the debt, but nothing in the
//     unfreeze path ever runs again for a dispute that is already closed. The
//     wallet would sit frozen after the customer had paid what they owed, and
//     only a hand-written UPDATE would fix it.
//
// So: a freeze answers "money is actively in dispute"; debt answers "you owe us
// money". They are different refusals with different remedies, and the truth
// table already distinguishes them.
//
// # What a freeze does NOT do yet
//
// AUTO-TOP-UP SUPPRESSION IS PHASE 2. Auto top-up does not exist (plan §3 puts it
// in P2), so there is nothing here to suppress — but when it lands it MUST consult
// the freeze: a wallet frozen by a chargeback that then automatically charges the
// same card again is the worst possible sequence, because the card most likely to
// be disputed is the one that just was. The hold set is the thing to read, and
// `Wallet.AdmissionStatus() == FROZEN` is the one-line form of it.
type FreezeHoldKind string

const (
	// FreezeHoldDispute is a chargeback holding the wallet. Released when the
	// dispute stops being open — won, lost, prevented, or an inquiry that closed.
	FreezeHoldDispute FreezeHoldKind = "dispute"
	// FreezeHoldLifecycle is BS-8's org.deleted / org.merged freeze. It is never
	// released by a dispute path: a won chargeback does not un-delete an org.
	FreezeHoldLifecycle FreezeHoldKind = "lifecycle"
	// FreezeHoldManual is an operator's.
	FreezeHoldManual FreezeHoldKind = "manual"
	// FreezeHoldLegacy is what the schema recorded for a wallet that was
	// already frozen when the table was created and whose reason did not name a
	// dispute. Only an audited operator override clears one.
	FreezeHoldLegacy FreezeHoldKind = "legacy"
)

// Valid reports whether the kind is one this binary knows.
func (k FreezeHoldKind) Valid() bool {
	switch k {
	case FreezeHoldDispute, FreezeHoldLifecycle, FreezeHoldManual, FreezeHoldLegacy:
		return true
	}
	return false
}

// FreezeHold is one reason the wallet is frozen.
type FreezeHold struct {
	HoldID        int64
	WalletID      string
	SubjectID     string
	Kind          FreezeHoldKind
	Key           string
	Reason        string
	Actor         string
	PlacedAt      time.Time
	ReleasedAt    *time.Time
	ReleaseReason string
	ReleaseActor  string
}

// Active reports whether the hold still holds.
func (h FreezeHold) Active() bool { return h.ReleasedAt == nil }

// Age is how long the hold has been in place.
func (h FreezeHold) Age(now time.Time) time.Duration { return now.Sub(h.PlacedAt) }

// ManualFreezeHoldKey is the key every operator freeze on ONE wallet shares.
//
// One key per wallet rather than one per request: a wallet is either manually
// frozen or it is not, and a per-request key would accumulate holds nobody could
// enumerate a reason to release. An operator who wants a second,
// differently-justified freeze is describing an audit-trail entry, which the ops
// audit log already provides.
//
// It is PER WALLET, and the first version was not — it was the bare string
// `operator`, which the active-hold uniqueness makes global. So manually freezing
// a second wallet anywhere in the deployment collided with the first one's hold,
// was refused as a foreign owner, and left that wallet unfrozen: a freeze an
// operator asked for and did not get. Only the keys that are GLOBALLY unique at
// the provider (a dispute id) may be global here; everything else carries the
// subject it belongs to.
func ManualFreezeHoldKey(subjectID string) string { return "operator:" + subjectID }

// AcquireFreezeHoldCommand places one hold.
//
// The reason is MANDATORY and the actor is mandatory for a manual hold: a freeze
// with no attribution is a customer who cannot spend and a support engineer who
// cannot say why.
type AcquireFreezeHoldCommand struct {
	SubjectID string
	Kind      FreezeHoldKind
	Key       string
	Reason    string
	Actor     string
	Now       time.Time
	// OverrideFloorVersion is the wallet `version` an audited override must have
	// been granted AT OR AFTER in order to suppress this hold. It is how an override
	// stops covering money that moved after it was granted.
	//
	// The hole it closes is an inquiry that escalates. Stripe announces an inquiry
	// (`warning_needs_response`) and a chargeback under ONE dispute id, and an
	// inquiry withdraws nothing; so an operator can reasonably override the freeze an
	// inquiry took. If that inquiry later escalates and the provider takes the money,
	// a suppression keyed only on the dispute id would go on honouring a decision
	// made when nothing had been withdrawn — leaving the wallet trading against a
	// chargeback that has actually removed funds, with the override's own audit line
	// as the only trace.
	//
	// It is a VERSION rather than a timestamp, and that is a correction a review
	// earned. Comparing two wall clocks decides "which happened first" by NTP skew
	// between two hosts; the wallet's `version` is a single authoritative sequence
	// that every mutating transaction advances, and both sides read it under the same
	// wallet lock — so lock order and version order are one order, with no clock in
	// the comparison at all.
	//
	// The floor is the WITHDRAWAL's own version (`debit_wallet_version`), which is
	// stable across redeliveries: an override granted at or after it keeps
	// suppressing forever, and one granted before is superseded by the withdrawal it
	// could not have known about. Zero means nothing has been withdrawn, so any
	// override suppresses.
	OverrideFloorVersion int64
}

// Validate rejects a hold that could not be released deliberately later.
func (c AcquireFreezeHoldCommand) Validate() error {
	if err := ValidateSubjectID(c.SubjectID); err != nil {
		return err
	}
	if !c.Kind.Valid() {
		return ErrInvalidRequest("unknown freeze hold kind " + string(c.Kind))
	}
	if c.Key == "" {
		return ErrInvalidRequest("a freeze hold needs a key: it is what releases it later")
	}
	if c.Reason == "" {
		return ErrInvalidRequest("a freeze hold needs a reason")
	}
	if c.Kind == FreezeHoldManual && c.Actor == "" {
		return ErrInvalidRequest("a manual freeze needs a named actor")
	}
	return nil
}

// ReleaseFreezeHoldCommand releases one hold and clears the freeze only if no
// other hold remains.
type ReleaseFreezeHoldCommand struct {
	SubjectID string
	Kind      FreezeHoldKind
	Key       string
	Reason    string
	Actor     string
	// Force releases EVERY active hold rather than the named one.
	//
	// It is the only way to clear a dispute's or a legacy hold by hand, and it
	// requires an actor and a reason for that reason. It does not touch the
	// dispute row: the dispute is still open at the provider, and pretending
	// otherwise is what the manual-close verb refuses to do.
	Force bool
	Now   time.Time
}

// Validate rejects an unattributed override.
func (c ReleaseFreezeHoldCommand) Validate() error {
	if err := ValidateSubjectID(c.SubjectID); err != nil {
		return err
	}
	if !c.Force && !c.Kind.Valid() {
		return ErrInvalidRequest("unknown freeze hold kind " + string(c.Kind))
	}
	if !c.Force && c.Key == "" {
		return ErrInvalidRequest("a freeze hold release needs the key it releases")
	}
	if c.Reason == "" {
		return ErrInvalidRequest("a freeze hold release needs a reason")
	}
	if c.Force && c.Actor == "" {
		return ErrInvalidRequest(
			"a freeze override releases holds this process did not place; it needs a named actor")
	}
	return nil
}

// FreezeResult reports what a hold operation did.
type FreezeResult struct {
	Wallet Wallet
	// Changed is true when this call placed or released a hold. A second identical
	// acquire is a no-op and says so, which is what makes a redelivered
	// dispute event cheap.
	Changed bool
	// FrozeWallet / ThawedWallet report the transition of the DERIVED freeze, as
	// opposed to the hold. A second dispute freezes nothing new; the last release
	// is the one that thaws.
	FrozeWallet  bool
	ThawedWallet bool
	// RemainingHolds is how many holds are still active after the call. It is what
	// the "unfreeze only if no other open dispute holds the wallet" property is
	// asserted on.
	RemainingHolds int
	// ReleasedHolds names what a Force release cleared, for the audit line.
	ReleasedHolds []string
	// Suppressed is true when a hold was NOT placed because an operator's audited
	// override had already released that exact hold.
	//
	// It is reported rather than folded into `Changed` because the two mean opposite
	// things to a reader: `Changed == false` on an acquire ordinarily means "the hold
	// was already there, the wallet is frozen", and this means "the wallet is
	// deliberately NOT frozen for a dispute that is still open". A caller that cannot
	// tell them apart cannot log the second one, and an unlogged suppression is a
	// customer trading against a live chargeback with no record of who allowed it.
	Suppressed bool
}

// ErrFreezeStillHeld is the refusal a release gets when the named hold is not
// the last one and the caller asked for the freeze to be gone.
//
// It is not used by the ordinary dispute path — which releases its own hold and
// is content to leave the wallet frozen for somebody else's — but by an operator
// asking "clear this freeze" and being told what is still holding it.
func ErrFreezeStillHeld(subjectID string, remaining int) *ProtocolError {
	return &ProtocolError{
		Code: CodeFreezeHoldHeld, Status: http.StatusConflict,
		Message: "the wallet for " + subjectID + " is still held by " + itoa(remaining) +
			" other freeze hold(s); release them or use an audited override",
		Rule: "B4a-freeze-holds", Alert: billingcontract.AlertNone,
	}
}

// itoa is a local, allocation-free integer formatter. The domain package
// deliberately imports nothing beyond the standard library and the projection.
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
