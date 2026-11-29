package billingattemptrepo

import (
	"testing"

	"tokamak/contract/billingcontract"
)

// TestUnfinishedStateGroupsCoverEveryNonTerminalState is the guard on
// CountUnfinished's optimisation.
//
// The three groups exist to match the partial indexes the schema installs, so the
// boot probe can be answered from an index instead of a sequential scan. That
// optimisation is only sound if the groups are EXACTLY the non-terminal states —
// and it fails silently in the dangerous direction: a state missing from the
// groups is a state the probe cannot see, so an attempt sitting in it would be
// reported as "no durable work outstanding" and its credit hold would be
// abandoned when the operator disabled the loops.
//
// A new AttemptState added to the contract therefore has to fail here rather than
// quietly narrow the probe.
func TestUnfinishedStateGroupsCoverEveryNonTerminalState(t *testing.T) {
	grouped := map[string]int{}
	for _, group := range unfinishedStateGroups {
		for _, s := range group {
			grouped[s]++
		}
	}

	for _, s := range billingcontract.AllAttemptStates() {
		name := string(s)
		switch {
		case s.IsTerminal():
			if grouped[name] > 0 {
				t.Errorf("terminal state %s appears in unfinishedStateGroups; counting it would "+
					"make every settled attempt look like outstanding work and keep the loops "+
					"running forever", name)
			}
		default:
			switch grouped[name] {
			case 0:
				t.Errorf("non-terminal state %s is in NO group, so CountUnfinished cannot see it; "+
					"an attempt in that state would be reported as no outstanding work and its "+
					"credit hold abandoned", name)
			case 1:
				// Exactly once, as required.
			default:
				t.Errorf("state %s appears in %d groups; it would be counted more than once",
					name, grouped[name])
			}
		}
	}

	// And nothing invented: every grouped value must be a real contract state.
	known := map[string]bool{}
	for _, s := range billingcontract.AllAttemptStates() {
		known[string(s)] = true
	}
	for name := range grouped {
		if !known[name] {
			t.Errorf("unfinishedStateGroups contains %q, which is not an AttemptState; the "+
				"query would silently match nothing for it", name)
		}
	}
}
