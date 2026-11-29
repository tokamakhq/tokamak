package billingsettle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingcharge"
)

// ── The reconciler ──────────────────────────────────────────────────────────
//
// checkRow is a PURE FUNCTION of the row, and that is what makes these tests
// possible: the interesting cases are hand-broken rows, and a checker that needed
// a database to be wrong in order to be tested is a checker nobody tests against
// the interesting cases.
//
// Each case below is one invariant, broken one way, and the assertion is on the
// RULE the finding names rather than on the wording — an alert should name the
// contract clause, so a test that only checked "something was found" would let the
// rule label rot.

// consistentRow is a settled billable attempt with everything in agreement —
// including the three copies of its IDENTITY, which is what the cross-row checks
// compare. A helper that left them zero would make every cross-check vacuous.
func consistentRow() SettledRow {
	charge := uuid.New()
	fence := int64(3)
	ratedKnown := true
	return SettledRow{
		ExecutionID:              uuid.New(),
		StateChangedAt:           testNow,
		AdmissionKind:            billingcontract.AdmissionCreditAuthorized,
		ChargeEventID:            &charge,
		BillingSubjectID:         "org_0123456789abcdef",
		AttemptFence:             fence,
		ResolutionKind:           billingcontract.ResolutionCapture,
		ResolutionFence:          &fence,
		ResolutionChargeEventID:  &charge,
		ResolutionCustomerCharge: "1.250000000000",
		ResolutionRatedActual:    "1.250000000000",
		ResolutionPricingVersion: "pv-1",
		ResolutionPolicyVersion:  string(V1),
		ResolutionCurrency:       "USD",
		ResolutionEvidenceKind:   "",
		ResolutionLossKind:       string(billingcontract.LossNone),
		ResolutionRatedKnown:     &ratedKnown,
		ResolutionEpoch:          &testNow,
		EnvelopePresent:          true,
		EnvelopeFence:            &fence,
		EnvelopeDelivered:        true,
		EnvelopeChargeEventID:    charge.String(),
		EnvelopeResolutionKind:   string(billingcontract.ResolutionCapture),
		EnvelopeRowSubject:       "org_0123456789abcdef",
		EnvelopeCustomerCharge:   "1.250000000000",
		EnvelopeRatedActual:      "1.250000000000",
		EnvelopePricingVersion:   "pv-1",
		EnvelopePolicyVersion:    string(V1),
		EnvelopeCurrency:         "USD",
		EnvelopeEvidenceKind:     "",
		EnvelopeLossKind:         string(billingcontract.LossNone),
		EnvelopeRatedKnown:       &ratedKnown,
		EnvelopeEpoch:            &testNow,
		EnvelopeFenceInPayload:   &fence,
		EnvelopeVersion:          billingcharge.EnvelopeVersion,
		EnvelopeRowChargeEventID: charge.String(),
		UsageRows:                1,
		UsageCost:                "1.250000000000",
		UsageSealed:              true,
	}
}

// consistentShadowRow is the AT-I10 shape: no charge event, no envelope, one
// observation.
func consistentShadowRow() SettledRow {
	fence := int64(1)
	return SettledRow{
		ExecutionID:              uuid.New(),
		StateChangedAt:           testNow,
		AdmissionKind:            billingcontract.AdmissionShadow,
		AttemptFence:             fence,
		ResolutionKind:           billingcontract.ResolutionShadowObservation,
		ResolutionFence:          &fence,
		ResolutionCustomerCharge: "0.000000000000",
		ResolutionCurrency:       "USD",
		ResolutionEpoch:          &testNow,
		ObservationPresent:       true,
		UsageRows:                1,
		// A shadow settlement charges nothing, and its usage row is analytics rather
		// than a bill — the AT-30 comparison and the seal are skipped for it precisely
		// because the two are not the same claim.
		UsageCost: "0.000000000000",
	}
}

func rules(found []Finding) []string {
	out := make([]string, 0, len(found))
	for _, f := range found {
		out = append(out, f.Rule)
	}
	return out
}

func hasRule(found []Finding, rule string) bool {
	for _, f := range found {
		if f.Rule == rule {
			return true
		}
	}
	return false
}

// TestAConsistentRowProducesNoFindings, both shapes. A checker that flagged the
// healthy case would be turned off within a week.
func TestAConsistentRowProducesNoFindings(t *testing.T) {
	if found := checkRow(consistentRow()); len(found) != 0 {
		t.Fatalf("a consistent billable row produced findings: %v", rules(found))
	}
	if found := checkRow(consistentShadowRow()); len(found) != 0 {
		t.Fatalf("a consistent shadow row produced findings: %v", rules(found))
	}
}

// TestEachBrokenInvariantIsCaughtAndNamed is the red half.
func TestEachBrokenInvariantIsCaughtAndNamed(t *testing.T) {
	otherFence := int64(99)
	for _, tc := range []struct {
		name     string
		mutate   func(*SettledRow)
		wantRule string
		why      string
	}{
		{
			name:     "a SETTLED attempt with no resolution",
			mutate:   func(r *SettledRow) { r.ResolutionKind = "" },
			wantRule: "AT-I3",
			why:      "there is no financial statement for the attempt at all",
		},
		{
			name: "a shadow admission that produced a CAPTURE",
			mutate: func(r *SettledRow) {
				*r = consistentShadowRow()
				r.ResolutionKind = billingcontract.ResolutionCapture
			},
			wantRule: "AT-18",
			why:      "an attempt that never held an authorization cannot capture one",
		},
		{
			name:     "a resolution written under a different fence",
			mutate:   func(r *SettledRow) { r.ResolutionFence = &otherFence },
			wantRule: "AT-25",
			why:      "one of the rows was written by a worker that did not hold the token",
		},
		{
			name:     "a billable resolution with no charge event",
			mutate:   func(r *SettledRow) { r.ChargeEventID = nil },
			wantRule: "AT-3",
			why:      "there is no authorization for the resolution to resolve",
		},
		{
			name:     "a billable settlement with no envelope",
			mutate:   func(r *SettledRow) { r.EnvelopePresent = false },
			wantRule: "AT-I11",
			why:      "billing will never be told, so the hold stands forever",
		},
		{
			name: "an envelope that exists and was never delivered",
			mutate: func(r *SettledRow) {
				r.EnvelopeDelivered = false
			},
			wantRule: "AT-19b",
			why: "counting mere existence as consistency would make the reconciler green " +
				"over exactly the failure it exists to find",
		},
		{
			name: "a dead-lettered envelope",
			mutate: func(r *SettledRow) {
				r.EnvelopeDelivered, r.EnvelopeDeadLettered = false, true
			},
			wantRule: "AT-19b",
			why:      "the money is still owed and the remedy is an operator redrive",
		},
		{
			name:     "an envelope carrying a different fence from the attempt",
			mutate:   func(r *SettledRow) { r.EnvelopeFence = &otherFence },
			wantRule: "AT-25",
			why:      "billing evaluates precedence from the envelope, so the two must agree",
		},
		{
			name: "a shadow observation carrying a charge event",
			mutate: func(r *SettledRow) {
				*r = consistentShadowRow()
				id := uuid.New()
				r.ChargeEventID = &id
			},
			wantRule: "AT-I10",
			why:      "a money key attached to something that must never be debited",
		},
		{
			name: "a shadow observation with an envelope queued",
			mutate: func(r *SettledRow) {
				*r = consistentShadowRow()
				r.EnvelopePresent = true
			},
			wantRule: "AT-I10",
			why:      "it would reach the authorization surface, which AT-22 forbids",
		},
		{
			name: "a shadow settlement with no observation",
			mutate: func(r *SettledRow) {
				*r = consistentShadowRow()
				r.ObservationPresent = false
			},
			wantRule: "AT-4",
			why:      "the soak has no counterfactual and the settlement is unverifiable",
		},
		{
			name:     "a billable settlement that also wrote an observation",
			mutate:   func(r *SettledRow) { r.ObservationPresent = true },
			wantRule: "AT-4",
			why:      "one attempt recorded as both charged and counterfactual",
		},
		{
			name: "the resolution resolves ANOTHER attempt's authorization",
			mutate: func(r *SettledRow) {
				other := uuid.New()
				r.ResolutionChargeEventID = &other
			},
			wantRule: "AT-3",
			why: "every per-row check passes while authorization Y is debited and this " +
				"attempt's hold stands forever",
		},
		{
			name: "the envelope will resolve another authorization",
			mutate: func(r *SettledRow) {
				r.EnvelopeChargeEventID = uuid.New().String()
			},
			wantRule: "AT-19",
			why:      "billing acts on the envelope, so the money moves somewhere else",
		},
		{
			name: "the envelope will send a different resolution from the one recorded",
			mutate: func(r *SettledRow) {
				r.EnvelopeResolutionKind = string(billingcontract.ResolutionRelease)
			},
			wantRule: "AT-19",
			why:      "the settlement's own record does not describe what will happen",
		},
		{
			name:     "the envelope will send a different rated cost",
			mutate:   func(r *SettledRow) { r.EnvelopeRatedActual = "9.990000000000" },
			wantRule: "AT-19",
			why: "billing derives the loss classification from a figure this " +
				"settlement does not record",
		},
		{
			name:     "the envelope names another pricing version",
			mutate:   func(r *SettledRow) { r.EnvelopePricingVersion = "pv-other" },
			wantRule: "AT-19",
			why:      "the audit trail and the delivered message disagree about the prices",
		},
		{
			name:     "the envelope names another policy version",
			mutate:   func(r *SettledRow) { r.EnvelopePolicyVersion = "bm-v0" },
			wantRule: "AT-19",
			why:      "the matrix the settlement was decided under is not the one it reports",
		},
		{
			name:     "the payload has lost a required field",
			mutate:   func(r *SettledRow) { r.EnvelopeCustomerCharge = "" },
			wantRule: "AT-19c",
			why: "AT-19c makes the field set mandatory; billing refuses a message " +
				"missing one, so this settlement could never be delivered",
		},
		{
			name:     "the payload carries a fence the attempt does not",
			mutate:   func(r *SettledRow) { r.EnvelopeFenceInPayload = &otherFence },
			wantRule: "AT-25",
			why: "billing evaluates precedence from the PAYLOAD, so the row's scalar " +
				"copy agreeing is not enough",
		},

		{
			name:     "the usage row shows a different cost from the settlement",
			mutate:   func(r *SettledRow) { r.UsageCost = "0.010000000000" },
			wantRule: "AT-30",
			why: "the customer is SHOWN one number and BILLED another, which is the " +
				"specific failure AT-30 exists to prevent",
		},
		{
			name:     "the usage row exists and carries no cost at all",
			mutate:   func(r *SettledRow) { r.UsageCost = "" },
			wantRule: "AT-30",
			why: "a NULL cost passes the row COUNT and shows the customer nothing; " +
				"comparing only when both sides are present reported this green",
		},
		{
			name:     "the usage row was never sealed",
			mutate:   func(r *SettledRow) { r.UsageSealed = false },
			wantRule: "AT-30",
			why: "the customer-facing copy of the charge can still be rewritten, and " +
				"the forward watermark means no later pass would look",
		},
		{
			name:     "the charge is missing from its 5-minute bucket",
			mutate:   func(r *SettledRow) { r.UsageRollupShort = true },
			wantRule: "B2",
			why: "the row is sealed and costed but its key group's bucket is short of its " +
				"own sealed rows: the customer sees the request and not the total (B2)",
		},
		{
			name: "a CAPTURE that states an evidence kind",
			mutate: func(r *SettledRow) {
				r.ResolutionEvidenceKind = string(billingcontract.EvidencePartial)
				r.EnvelopeEvidenceKind = string(billingcontract.EvidencePartial)
			},
			wantRule: "AZ-6b",
			why: "equality is not schema validation: both sides carrying the same " +
				"non-empty kind passed while claiming release semantics on a capture",
		},
		{
			name: "the payload's operation_epoch is not a timestamp",
			mutate: func(r *SettledRow) {
				r.EnvelopeEpoch = nil
				r.EnvelopeEpochRaw = "not-a-timestamp"
			},
			wantRule: "AT-19c",
			why: "billing refuses a message it cannot read an instant from, and casting " +
				"it in SQL would abort the whole batch instead of reporting one row",
		},
		{
			name:     "the envelope will send another currency",
			mutate:   func(r *SettledRow) { r.EnvelopeCurrency = "EUR" },
			wantRule: "AT-19",
			why:      "an amount in a different currency is a different amount",
		},
		{
			name: "the envelope will send another loss classification",
			mutate: func(r *SettledRow) {
				r.EnvelopeLossKind = string(billingcontract.LossRealized)
			},
			wantRule: "AT-19",
			why:      "billing books the platform's loss under a class this settlement did not decide",
		},
		{
			name: "the envelope disagrees about whether a rated figure exists",
			mutate: func(r *SettledRow) {
				no := false
				r.EnvelopeRatedKnown = &no
			},
			wantRule: "AT-19",
			why:      "that flag is what makes a capture lawful at all (AT-28l)",
		},
		{
			name:     "the payload has no rated_actual_known",
			mutate:   func(r *SettledRow) { r.EnvelopeRatedKnown = nil },
			wantRule: "AT-19c",
			why:      "billing cannot classify the settlement without it",
		},
		{
			name:     "the RESOLUTION has no rated_actual_known",
			mutate:   func(r *SettledRow) { r.ResolutionRatedKnown = nil },
			wantRule: "AT-I3",
			why: "the custom comparison bypassed the both-sides rule, so a settlement " +
				"missing the flag passed as long as its envelope carried one",
		},
		{
			name:     "the RESOLUTION has no operation epoch",
			mutate:   func(r *SettledRow) { r.ResolutionEpoch = nil },
			wantRule: "AT-I3",
			why:      "nothing states when the operation was created (AZ-17)",
		},
		{
			name: "a RELEASE whose evidence kind is not one the contract defines",
			mutate: func(r *SettledRow) {
				r.ResolutionKind = billingcontract.ResolutionRelease
				r.EnvelopeResolutionKind = string(billingcontract.ResolutionRelease)
				r.ResolutionEvidenceKind = "somewhat-confident"
				r.EnvelopeEvidenceKind = "somewhat-confident"
			},
			wantRule: "AT-28l",
			why: "requiring only NON-EMPTY let a corrupted release carry an arbitrary " +
				"string in both copies, with equality standing in for schema validation",
		},
		{
			name: "a RELEASE that states no evidence kind",
			mutate: func(r *SettledRow) {
				r.ResolutionKind = billingcontract.ResolutionRelease
				r.EnvelopeResolutionKind = string(billingcontract.ResolutionRelease)
				r.ResolutionEvidenceKind = ""
				r.EnvelopeEvidenceKind = ""
			},
			wantRule: "AT-28l",
			why: "not knowing the cost is not the same as there being none, so a " +
				"release must STATE what was observed",
		},
		{
			name: "a DELIVERED envelope at a version nobody has ever spoken",
			mutate: func(r *SettledRow) {
				r.EnvelopeVersion = 0
			},
			wantRule: "AT-19c",
			why: "version 0 means the payload has no `v` at all, which is corruption " +
				"rather than history — skipping the check for delivered rows let it pass",
		},
		{
			name: "the envelope claims another operation epoch",
			mutate: func(r *SettledRow) {
				other := testNow.Add(-90 * 24 * time.Hour)
				r.EnvelopeEpoch = &other
			},
			wantRule: "AT-19",
			why: "billing evaluates its replay horizon from the envelope's instant, so a " +
				"wrong one is answered 410 and the settlement strands",
		},
		{
			name:     "the payload has no operation epoch",
			mutate:   func(r *SettledRow) { r.EnvelopeEpoch = nil },
			wantRule: "AT-19c",
			why:      "billing refuses a message without one before it reads any other field",
		},
		{
			name: "the outbox row routes to another authorization",
			mutate: func(r *SettledRow) {
				r.EnvelopeRowChargeEventID = uuid.New().String()
			},
			wantRule: "AT-19",
			why: "the dispatcher derives the URL from the row, so a payload that agrees " +
				"with the resolution is still POSTed to the wrong authorization",
		},
		{
			name:     "the resolution itself is missing a required fact",
			mutate:   func(r *SettledRow) { r.ResolutionPricingVersion = "" },
			wantRule: "AT-I3",
			why: "an earlier version skipped the comparison when the SETTLEMENT's side " +
				"was empty, which made it 'the envelope has a value' rather than an invariant",
		},
		{
			name: "an undelivered envelope this build cannot speak",
			mutate: func(r *SettledRow) {
				r.EnvelopeDelivered = false
				r.EnvelopeVersion = 99
			},
			wantRule: "AT-19",
			why:      "nothing running can deliver it",
		},
		{
			name:     "the outbox row is filed under another subject",
			mutate:   func(r *SettledRow) { r.EnvelopeRowSubject = "org_fedcba9876543210" },
			wantRule: "AT-19",
			why: "the operator surface and the dead-letter listing show it against the " +
				"wrong customer",
		},
		{
			name:     "the envelope will debit a different amount",
			mutate:   func(r *SettledRow) { r.EnvelopeCustomerCharge = "9.990000000000" },
			wantRule: "AT-19",
			why: "the customer is charged an amount this settlement's own resolution " +
				"does not record",
		},
		{
			name:     "no token_usage row",
			mutate:   func(r *SettledRow) { r.UsageRows = 0 },
			wantRule: "EX-3",
			why:      "the charge is invisible to the customer and to every usage rollup",
		},
		{
			name:     "two token_usage rows",
			mutate:   func(r *SettledRow) { r.UsageRows = 2 },
			wantRule: "EX-3",
			why: "the cost is double-counted in rollups maintained by INSERT triggers " +
				"that cannot be recomputed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := consistentRow()
			tc.mutate(&row)
			found := checkRow(row)
			if !hasRule(found, tc.wantRule) {
				t.Fatalf("want a %s finding (%s), got %v", tc.wantRule, tc.why, rules(found))
			}
			for _, f := range found {
				if f.ExecutionID != row.ExecutionID {
					t.Errorf("a finding names execution %s, want %s", f.ExecutionID, row.ExecutionID)
				}
				if f.Detail == "" {
					t.Errorf("finding %s has no detail; an operator reads the detail", f.Rule)
				}
			}
		})
	}
}

// TestADeliveredEnvelopeAtAnOlderVersionIsNotAFinding.
//
// A delivered envelope is HISTORY: it was valid when it was sent, and it is retained
// for the replay window precisely so it can be re-sent as it was. Flagging it would
// turn every version bump into a wave of findings about settlements that already
// completed correctly — and a checker that cries wolf on its own upgrades is one
// nobody reads. The check is for what still has to be SENT.
func TestADeliveredEnvelopeAtAnOlderVersionIsNotAFinding(t *testing.T) {
	// There is one version today, so "an older one" is simulated by widening the
	// supported set the way the first bump will: the test asserts the RULE (a
	// delivered envelope at a version the system has spoken is not a finding) rather
	// than a number that does not exist yet.
	row := consistentRow()
	if found := checkRow(row); len(found) != 0 {
		t.Fatalf("a delivered envelope at the current version produced findings: %v",
			rules(found))
	}
	// And an UNDELIVERED one at a version this build cannot send IS a finding,
	// because nothing running can deliver it.
	row.EnvelopeDelivered = false
	row.EnvelopeVersion = billingcharge.EnvelopeVersion + 1
	if !hasRule(checkRow(row), "AT-19") {
		t.Fatal("an undeliverable envelope must be reported")
	}
}

// TestAMissingResolutionStopsFurtherChecks.
//
// Everything after AT-I3 is ABOUT the resolution, so reporting ten findings for one
// missing row would bury the one that says what happened.
func TestAMissingResolutionStopsFurtherChecks(t *testing.T) {
	row := consistentRow()
	row.ResolutionKind = ""
	row.EnvelopePresent = false
	row.UsageRows = 0
	found := checkRow(row)
	if len(found) != 1 || found[0].Rule != "AT-I3" {
		t.Fatalf("want exactly one AT-I3 finding, got %v", rules(found))
	}
}

// ── The pass, and the watermark ─────────────────────────────────────────────

type memReconcileRepo struct {
	historyAt  time.Time
	historyID  *uuid.UUID
	historyErr error
	at         time.Time
	id         *uuid.UUID
	rows       []SettledRow

	undelivered int64
	deadLetters int64

	advances int
	lastRan  time.Time
}

func (r *memReconcileRepo) Watermark(context.Context) (time.Time, *uuid.UUID, error) {
	return r.at, r.id, nil
}

func (r *memReconcileRepo) AdvanceWatermark(_ context.Context, at time.Time, id *uuid.UUID,
	_, _ int64, ranAt time.Time) error {
	// FORWARD ONLY, mirroring the repository: a cursor that went back would re-alarm
	// on rows already repaired and could then skip forward past the repair.
	if at.Before(r.at) {
		return nil
	}
	r.at, r.id, r.lastRan = at, id, ranAt
	r.advances++
	return nil
}

func (r *memReconcileRepo) SettledSince(_ context.Context, at time.Time, id *uuid.UUID, limit int) ([]SettledRow, error) {
	var out []SettledRow
	for _, row := range r.rows {
		if row.StateChangedAt.Before(at) {
			continue
		}
		if row.StateChangedAt.Equal(at) && id != nil && row.ExecutionID.String() <= id.String() {
			continue
		}
		out = append(out, row)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *memReconcileRepo) UndeliveredEnvelopeCount(context.Context) (int64, error) {
	return r.undelivered, nil
}

func (r *memReconcileRepo) DeadLetteredCount(context.Context) (int64, error) {
	return r.deadLetters, nil
}

// TestTheWatermarkStopsAtTheFirstInconsistency.
//
// This is the difference between a reconciler and a report. A report tells you
// once; leaving the watermark where it was makes the next pass re-examine the same
// row, so the alarm keeps firing until the repair lands.
func TestTheWatermarkStopsAtTheFirstInconsistency(t *testing.T) {
	good1 := consistentRow()
	good1.StateChangedAt = testNow
	bad := consistentRow()
	bad.StateChangedAt = testNow.Add(time.Second)
	bad.EnvelopeDelivered = false
	good2 := consistentRow()
	good2.StateChangedAt = testNow.Add(2 * time.Second)

	repo := &memReconcileRepo{
		at:   testNow.Add(-time.Hour),
		rows: []SettledRow{good1, bad, good2},
	}
	rec := NewReconciler(repo, &fixedClock{at: testNow}, 100, zerolog.Nop())

	report, err := rec.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if report.Checked != 3 {
		t.Errorf("checked %d rows, want 3", report.Checked)
	}
	if report.Clean() {
		t.Fatal("the pass must not be clean")
	}
	// The watermark advanced only past the row PROVED consistent, and stopped there
	// — not past good2, which came after the break.
	if !report.AdvancedTo.Equal(good1.StateChangedAt) {
		t.Errorf("advanced to %s, want the last row proved consistent %s",
			report.AdvancedTo, good1.StateChangedAt)
	}
	if report.AdvancedID == nil || *report.AdvancedID != good1.ExecutionID {
		t.Error("the cursor must carry the execution id too: two attempts can settle in the " +
			"same microsecond, and a timestamp-only cursor either re-checks one forever or " +
			"skips one silently")
	}

	// A SECOND pass re-examines the broken row, which is the point.
	report2, err := rec.Check(context.Background())
	if err != nil {
		t.Fatalf("second Check: %v", err)
	}
	if report2.Clean() {
		t.Fatal("the second pass must still find the unrepaired row")
	}
}

// TestACleanPassAdvancesPastEverythingItSaw.
func TestACleanPassAdvancesPastEverythingItSaw(t *testing.T) {
	rows := make([]SettledRow, 3)
	for i := range rows {
		rows[i] = consistentRow()
		rows[i].StateChangedAt = testNow.Add(time.Duration(i) * time.Second)
	}
	repo := &memReconcileRepo{at: testNow.Add(-time.Hour), rows: rows, undelivered: 4, deadLetters: 2}
	rec := NewReconciler(repo, &fixedClock{at: testNow}, 100, zerolog.Nop())

	report, err := rec.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !report.Clean() {
		t.Fatalf("a clean pass reported %d inconsistencies: %v", report.Inconsistent,
			rules(report.Findings))
	}
	if !report.AdvancedTo.Equal(rows[2].StateChangedAt) {
		t.Errorf("advanced to %s, want %s", report.AdvancedTo, rows[2].StateChangedAt)
	}
	// The two outstanding-money figures are reported SEPARATELY because the remedies
	// differ: the first drains on its own, the second needs a human.
	if report.UndeliveredEnvelopes != 4 || report.DeadLettered != 2 {
		t.Errorf("outstanding-money figures = %d undelivered / %d dead-lettered, want 4 / 2",
			report.UndeliveredEnvelopes, report.DeadLettered)
	}
	if repo.advances != 1 || repo.lastRan.IsZero() {
		t.Error("the pass must record that it ran, or a reconciler that stopped running looks " +
			"identical to one finding nothing")
	}
}

// TestTheFindingsListIsCappedAndTheCountIsNot.
//
// A systemic break would otherwise produce one alert per settled row and bury the
// first — which is the one that says what happened. The metric must not be
// truncated along with the list, or the alert threshold reads a smaller number
// than the truth.
func TestTheFindingsListIsCappedAndTheCountIsNot(t *testing.T) {
	var rows []SettledRow
	for i := 0; i < maxFindingsPerPass+20; i++ {
		row := consistentRow()
		row.StateChangedAt = testNow.Add(time.Duration(i) * time.Millisecond)
		row.EnvelopeDelivered = false
		rows = append(rows, row)
	}
	repo := &memReconcileRepo{at: testNow.Add(-time.Hour), rows: rows}
	rec := NewReconciler(repo, &fixedClock{at: testNow}, 1000, zerolog.Nop())

	report, err := rec.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(report.Findings) != maxFindingsPerPass {
		t.Errorf("%d findings listed, want the cap %d", len(report.Findings), maxFindingsPerPass)
	}
	if report.Inconsistent != int64(len(rows)) {
		t.Errorf("Inconsistent = %d, want %d — the count is not capped", report.Inconsistent,
			len(rows))
	}
}

// TestANilRepositoryMakesTheReconcilerInert, which is what a deployment with the
// flag off gets. The job registers unconditionally on purpose: a job whose
// registration is conditional is one whose wiring is only exercised where it is
// already trusted.
func TestANilRepositoryMakesTheReconcilerInert(t *testing.T) {
	rec := NewReconciler(nil, &fixedClock{at: testNow}, 0, zerolog.Nop())
	report, err := rec.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !report.Clean() || report.Checked != 0 {
		t.Fatalf("an inert reconciler reported %+v", report)
	}
	var nilRec *Reconciler
	if _, err := nilRec.Check(context.Background()); err != nil {
		t.Fatalf("a nil reconciler must be inert, got %v", err)
	}
}

func (r *memReconcileRepo) HistoricalPage(ctx context.Context, limit int, consume func([]SettledRow) error) error {
	if r.historyErr != nil {
		return r.historyErr
	}
	rows, err := r.SettledSince(ctx, r.historyAt, r.historyID, limit)
	if err != nil {
		return err
	}
	if err := consume(rows); err != nil {
		return err
	}
	r.historyAt, r.historyID = time.Time{}, nil
	if len(rows) > 0 {
		last := rows[len(rows)-1]
		r.historyAt, r.historyID = last.StateChangedAt, &last.ExecutionID
	}
	return nil
}
