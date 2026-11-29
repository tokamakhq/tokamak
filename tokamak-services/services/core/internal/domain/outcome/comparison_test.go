package outcome

import (
	"fmt"
	"testing"

	"github.com/shopspring/decimal"
)

func sampleRows(n int, cost string, offset int64) []ComparisonRow {
	out := []ComparisonRow{}
	ms := float64(100)
	for i := 0; i < n; i++ {
		id := offset + int64(i)
		out = append(out, ComparisonRow{ID: fmt.Sprint(id), OutcomeID: &id, Acceptance: "accepted", State: "completed", Cost: decimal.RequireFromString(cost), Executions: 1, Priced: 1, DurationMS: &ms, Models: "model-a", AcceptanceDefinition: "grounded-v1"})
	}
	return out
}
func TestComparisonIncludesFailedWorkAndUnknownIsNotFree(t *testing.T) {
	b, c := sampleRows(1000, "1", 1), sampleRows(1000, "0.8", 2000)
	e := Experiment{SLOMS: 500}
	out := CompareCohorts(e, b, c)
	if !out.Promotable {
		t.Fatal(out.Reasons)
	}
	c[0].Acceptance = "rejected"
	out = CompareCohorts(e, b, c)
	if out.Candidate.Cost.String() != "800" || out.Candidate.Accepted != 999 {
		t.Fatal(out.Candidate)
	}
	c[0].Priced = 0
	out = CompareCohorts(e, b, c)
	if out.Promotable || out.Candidate.Coverage >= 1 {
		t.Fatal("missing price allowed promotion")
	}
	for i := range c {
		c[i].Acceptance = "rejected"
	}
	out = CompareCohorts(e, b, c)
	if out.Candidate.CostPerAccepted != nil {
		t.Fatal("zero accepted reported as free")
	}
}
func TestComparisonRejectsSmallPendingCrossModelAndSharedOutcomes(t *testing.T) {
	e := Experiment{SLOMS: 500}
	b, c := sampleRows(30, "1", 1), sampleRows(30, "0.1", 100)
	if CompareCohorts(e, b, c).Promotable {
		t.Fatal("30 perfect cases cannot establish 2pp tolerance")
	}
	b, c = sampleRows(1000, "1", 1), sampleRows(1000, "0.1", 2000)
	c[0].OutcomeID = b[0].OutcomeID
	if CompareCohorts(e, b, c).Promotable {
		t.Fatal("shared outcome allowed")
	}
	c[0].OutcomeID = nil
	c[0].Acceptance = "pending"
	if CompareCohorts(e, b, c).Promotable {
		t.Fatal("pending allowed")
	}
	c[0].Acceptance = "accepted"
	c[0].Models = "different-model"
	if CompareCohorts(e, b, c).Promotable {
		t.Fatal("cross-model promotion allowed")
	}
}
