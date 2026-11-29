package billingcontract

import (
	"errors"
	"testing"
)

// TestProvisioningTransitionTableIsTotal proves the table covers every state
// exactly once, so no state can be reached whose outgoing edges are undefined
// (which CheckProvisioningTransition would report as "unknown state" — an
// error the caller cannot act on).
func TestProvisioningTransitionTableIsTotal(t *testing.T) {
	states := AllProvisioningStates()
	if len(states) != len(provisioningTransitions) {
		t.Fatalf("AllProvisioningStates has %d entries, transition table has %d",
			len(states), len(provisioningTransitions))
	}
	for _, state := range states {
		if !ValidProvisioningState(state) {
			t.Errorf("state %q listed but absent from the transition table", state)
		}
		for _, next := range ProvisioningTransitionsFrom(state) {
			if !ValidProvisioningState(next) {
				t.Errorf("state %q points at unknown state %q", state, next)
			}
		}
	}
	if ValidProvisioningState(ProvisioningUnset) {
		t.Error("the zero value must not be a valid state")
	}
}

// TestProvisioningTerminality pins which states are terminal. FAILED is
// deliberately NOT terminal (PP-6 operator retry); ABANDONED is the terminal
// twin. Collapsing them would either forbid the retry or make "terminal"
// untrue.
func TestProvisioningTerminality(t *testing.T) {
	terminal := map[ProvisioningState]bool{
		ProvisioningBlocked:   true,
		ProvisioningAbandoned: true,
	}
	for _, state := range AllProvisioningStates() {
		if got := ProvisioningTerminal(state); got != terminal[state] {
			t.Errorf("ProvisioningTerminal(%q) = %v, want %v", state, got, terminal[state])
		}
	}
}

// TestCheckProvisioningTransition walks the whole matrix: every ordered pair
// of states is either in the table (and accepted) or absent (and refused).
// Writing it as an exhaustive sweep rather than a list of happy paths is what
// makes an accidentally-added edge a test failure.
func TestCheckProvisioningTransition(t *testing.T) {
	allowed := map[ProvisioningState]map[ProvisioningState]bool{}
	for _, from := range AllProvisioningStates() {
		allowed[from] = map[ProvisioningState]bool{}
		for _, to := range ProvisioningTransitionsFrom(from) {
			allowed[from][to] = true
		}
	}
	for _, from := range AllProvisioningStates() {
		for _, to := range AllProvisioningStates() {
			reason := ReasonNone
			switch to {
			case ProvisioningFailed, ProvisioningBlocked, ProvisioningAbandoned:
				reason = ReasonTimeout
			case ProvisioningUnset, ProvisioningRequested, ProvisioningCore, ProvisioningBoth, ProvisioningActive:
				// no failure reason
			}
			err := CheckProvisioningTransition(from, to, reason)
			if allowed[from][to] {
				if err != nil {
					t.Errorf("%s -> %s: unexpected error %v", from, to, err)
				}
				continue
			}
			if !errors.Is(err, ErrProvisioningNotPermitted) {
				t.Errorf("%s -> %s: err = %v, want ErrProvisioningNotPermitted", from, to, err)
			}
		}
	}
}

// TestCheckProvisioningTransitionRejectsUnknownStates keeps the checker from
// silently accepting a typo'd or newly-invented state name.
func TestCheckProvisioningTransitionRejectsUnknownStates(t *testing.T) {
	if err := CheckProvisioningTransition("NOPE", ProvisioningCore, ReasonNone); !errors.Is(err, ErrProvisioningUnknownState) {
		t.Errorf("unknown from-state: err = %v", err)
	}
	if err := CheckProvisioningTransition(ProvisioningRequested, "NOPE", ReasonNone); !errors.Is(err, ErrProvisioningUnknownState) {
		t.Errorf("unknown to-state: err = %v", err)
	}
	if err := CheckProvisioningTransition(ProvisioningUnset, ProvisioningRequested, ReasonNone); !errors.Is(err, ErrProvisioningUnknownState) {
		t.Errorf("unset from-state: err = %v", err)
	}
}

// TestProvisioningFailureReasonDiscipline: a failure transition must name a
// reason from the closed set, and a forward transition must not carry one.
//
// The second half matters as much as the first. A reason stamped on
// REQUESTED -> PROVISIONED_CORE would be recorded as if the step had failed,
// which is exactly the PP-5a mislabelling class of bug.
func TestProvisioningFailureReasonDiscipline(t *testing.T) {
	if err := CheckProvisioningTransition(ProvisioningRequested, ProvisioningFailed, ReasonNone); !errors.Is(err, ErrProvisioningReasonRequired) {
		t.Errorf("FAILED without reason: err = %v, want ErrProvisioningReasonRequired", err)
	}
	if err := CheckProvisioningTransition(ProvisioningRequested, ProvisioningFailed, "made_up"); !errors.Is(err, ErrProvisioningReasonInvalid) {
		t.Errorf("FAILED with off-set reason: err = %v, want ErrProvisioningReasonInvalid", err)
	}
	if err := CheckProvisioningTransition(ProvisioningRequested, ProvisioningCore, ReasonTimeout); !errors.Is(err, ErrProvisioningReasonInvalid) {
		t.Errorf("forward step carrying a reason: err = %v, want ErrProvisioningReasonInvalid", err)
	}
	for _, reason := range AllProvisioningFailureReasons() {
		if err := CheckProvisioningTransition(ProvisioningBoth, ProvisioningFailed, reason); err != nil {
			t.Errorf("reason %q rejected: %v", reason, err)
		}
	}
}

// TestDeadlineReachesTerminalFromEveryNonTerminalState is the invariant PP-5's
// "revoke, not silently left pending" depends on: the reaper must be able to
// drive ANY stuck intent to a terminal state. Without the PROVISIONED_BOTH ->
// FAILED edge this fails, and a stuck intent's key answers 503 forever.
func TestDeadlineReachesTerminalFromEveryNonTerminalState(t *testing.T) {
	for _, state := range AllProvisioningStates() {
		switch {
		case ProvisioningTerminal(state):
			continue
		case state == ProvisioningActive, state == ProvisioningFailed:
			// ACTIVE is excluded below; FAILED is already a failure and the
			// reaper closes it via ABANDONED, asserted separately.
			continue
		}
		// One reaper hop must reach FAILED (from which ABANDONED closes it).
		if err := CheckProvisioningTransition(state, ProvisioningFailed, ReasonTimeout); err != nil {
			t.Errorf("deadline reaper cannot fail an intent stuck in %q: %v", state, err)
		}
	}
	if err := CheckProvisioningTransition(ProvisioningFailed, ProvisioningAbandoned, ReasonTimeout); err != nil {
		t.Errorf("FAILED -> ABANDONED must close the intent: %v", err)
	}
	// ACTIVE is the exception and must stay one: its key is already bound and
	// PB-2 makes that binding immutable, so a deadline cannot un-provision it.
	if err := CheckProvisioningTransition(ProvisioningActive, ProvisioningFailed, ReasonTimeout); !errors.Is(err, ErrProvisioningNotPermitted) {
		t.Errorf("ACTIVE -> FAILED must be refused: err = %v", err)
	}
}

// TestProvisioningUsability pins PP-2: ACTIVE and only ACTIVE serves
// inference, and the refusal SHAPE differs between "not yet" and "never".
func TestProvisioningUsability(t *testing.T) {
	for _, state := range AllProvisioningStates() {
		usable := ProvisioningUsableForInference(state)
		refusal := ProvisioningRefusalFor(state)
		if state == ProvisioningActive {
			if !usable || refusal.Status != 0 {
				t.Errorf("ACTIVE: usable=%v refusal=%+v, want usable with no refusal", usable, refusal)
			}
			continue
		}
		if usable {
			t.Errorf("state %q must not serve inference", state)
		}
		switch state {
		case ProvisioningBlocked, ProvisioningFailed, ProvisioningAbandoned:
			if refusal.Status != 403 || refusal.Code != CodeOrgProvisioningFailed || refusal.Retryable {
				t.Errorf("state %q refusal = %+v, want 403 %s non-retryable", state, refusal, CodeOrgProvisioningFailed)
			}
		default:
			if refusal.Status != 503 || refusal.Code != CodeOrgProvisioningPending || !refusal.Retryable {
				t.Errorf("state %q refusal = %+v, want 503 %s retryable", state, refusal, CodeOrgProvisioningPending)
			}
		}
	}
	// Fail closed on an unknown/unset state: "we do not know" must read as
	// "not yet", never as "admit".
	for _, unknown := range []ProvisioningState{ProvisioningUnset, "WAT"} {
		if ProvisioningUsableForInference(unknown) {
			t.Errorf("unknown state %q must not serve inference", unknown)
		}
		if got := ProvisioningRefusalFor(unknown); got.Status != 503 {
			t.Errorf("unknown state %q refusal = %+v, want 503", unknown, got)
		}
	}
}

// TestProvisioningRevokesKey pins PP-5/PP-7a, including the asymmetry that
// makes the REASON part of the rule: a FAILED intent revokes when it timed out
// and does NOT when it failed for a reason an operator can retry (PP-6).
//
// Both halves are hazards. Missing the timeout case strands a key that answers
// 403 forever while reporting `status: active` — indistinguishable from a
// working credential, which is exactly what PP-7a forbids. Revoking on every
// FAILED destroys keys that a retry was about to revive.
func TestProvisioningRevokesKey(t *testing.T) {
	for _, tc := range []struct {
		state  ProvisioningState
		reason ProvisioningFailureReason
		want   bool
	}{
		{ProvisioningBlocked, ReasonSubjectNotAdmissible, true},
		{ProvisioningAbandoned, ReasonTimeout, true},
		{ProvisioningFailed, ReasonTimeout, true},
		// Retryable failures keep the key.
		{ProvisioningFailed, ReasonCoreInsert, false},
		{ProvisioningFailed, ReasonAuthPermanent, false},
		{ProvisioningFailed, ReasonPublicIDDivergence, false},
		// Live states never revoke.
		{ProvisioningRequested, ReasonNone, false},
		{ProvisioningCore, ReasonNone, false},
		{ProvisioningBoth, ReasonNone, false},
		{ProvisioningActive, ReasonNone, false},
	} {
		if got := ProvisioningRevokesKey(tc.state, tc.reason); got != tc.want {
			t.Errorf("ProvisioningRevokesKey(%q, %q) = %v, want %v", tc.state, tc.reason, got, tc.want)
		}
	}

	// Every state the reaper can drive an intent to must revoke, or the sweep
	// leaves a stranded key behind. This is the invariant the crash-window bug
	// violated: the reaper's target is FAILED(timeout), and if that did not
	// revoke inside the transition, nothing ever would.
	if !ProvisioningRevokesKey(ProvisioningFailed, ReasonTimeout) {
		t.Fatal("the deadline reaper's target state must revoke, or timed-out keys are stranded live")
	}
}

// TestDeriveBindingState pins PB-12's three-way classification, including the
// case that made the distinction necessary: a pending_org principal is
// UNUSABLE, not free-only.
func TestDeriveBindingState(t *testing.T) {
	cases := []struct {
		name             string
		hasSubject       bool
		hasPendingIntent bool
		want             BindingState
		paid, free       bool
	}{
		{"bound", true, false, BindingBound, true, true},
		// A PENDING INTENT WINS over a present subject, and this row is the
		// reason the precedence is that way round. The reverse (which an
		// earlier version had, reasoning that "the binding is the stronger
		// fact") is a PP-2 bypass: a key carrying a subject while its intent is
		// still REQUESTED would classify as `bound` and be admitted for PAID
		// inference against an org not yet confirmed in both views. Nothing
		// legitimate needs it — activation advances the intent and writes the
		// binding in one transaction, so the two never coexist in committed
		// state.
		{"subject present but intent still pending", true, true, BindingPendingOrg, false, false},
		{"pending org", false, true, BindingPendingOrg, false, false},
		{"legacy unbound", false, false, BindingLegacyUnbound, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveBindingState(tc.hasSubject, tc.hasPendingIntent)
			if got != tc.want {
				t.Fatalf("DeriveBindingState(%v, %v) = %q, want %q",
					tc.hasSubject, tc.hasPendingIntent, got, tc.want)
			}
			if BindingAdmitsPaidInference(got) != tc.paid {
				t.Errorf("paid admission for %q = %v, want %v", got, !tc.paid, tc.paid)
			}
			if BindingAdmitsFreeInference(got) != tc.free {
				t.Errorf("free admission for %q = %v, want %v", got, !tc.free, tc.free)
			}
			if BindingEnrollable(got) != tc.paid {
				t.Errorf("enrollable for %q = %v, want %v", got, !tc.paid, tc.paid)
			}
		})
	}
}

// TestValidBillingSubjectID pins BS-1's shape. It is the only part of a
// subject's validity auth can check locally (core owns the value), and without
// it the internal transition endpoint accepts any non-empty string as a payer
// — which activation then writes onto a key as an IMMUTABLE binding.
//
// The whitespace rows matter most: Go trims and would call " " unbound, while
// a naive database check would see a non-empty string and lock it forever,
// producing a key that reports unbound, refuses every mutation, and cannot be
// bound because it is already "bound".
func TestValidBillingSubjectID(t *testing.T) {
	for _, valid := range []string{
		"org_0123456789abcdef",
		"org_ffffffffffffffff",
		"org_0000000000000000",
	} {
		if !ValidBillingSubjectID(valid) {
			t.Errorf("ValidBillingSubjectID(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		" ",
		"   ",
		"org_",
		"org_0123456789abcde",       // 15 hex
		"org_0123456789abcdef0",     // 17 hex
		"org_0123456789ABCDEF",      // uppercase
		"org_0123456789abcdeg",      // non-hex
		" org_0123456789abcdef",     // leading space
		"org_0123456789abcdef ",     // trailing space
		"\norg_0123456789abcdef",    // leading newline
		"org_0123456789abcdef\n",    // trailing newline
		"xorg_0123456789abcdef",     // prefix junk
		"org_0123456789abcdef_more", // suffix junk
		"42",
		"organization_0123456789abcdef",
	} {
		if ValidBillingSubjectID(invalid) {
			t.Errorf("ValidBillingSubjectID(%q) = true, want false", invalid)
		}
	}
}

// TestClaimNamesArePinned freezes the claim names PB-7 governs. The
// credential-id name is the recorded deviation from PB-7's literal text (A2a
// shipped api_key_id); pinning it here is what makes the deviation visible
// rather than accidental.
func TestClaimNamesArePinned(t *testing.T) {
	for name, want := range map[string]string{
		"billing subject":  "tokamak.billing.subject_id",
		"credential class": "tokamak.principal.credential_class",
		"credential id":    "tokamak.principal.api_key_id",
	} {
		got := map[string]string{
			"billing subject":  ClaimBillingSubjectID,
			"credential class": ClaimCredentialClass,
			"credential id":    ClaimCredentialID,
		}[name]
		if got != want {
			t.Errorf("%s claim = %q, want %q", name, got, want)
		}
	}
}
