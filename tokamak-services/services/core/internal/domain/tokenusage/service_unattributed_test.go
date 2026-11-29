package tokenusage

import (
	"context"
	"testing"
	"time"
)

// unattributedRepo answers the per-organization query with one real org and
// the id-0 bucket, exactly the shape the repository's COALESCE produces.
type unattributedRepo struct {
	Repository
}

func (unattributedRepo) GetUsageByOrganization(context.Context, time.Time, time.Time) ([]OrgUsageSummary, error) {
	return []OrgUsageSummary{
		{OrganizationID: 1, OrganizationName: "Acme", TotalTokens: 29646850220},
		{OrganizationID: 0, OrganizationName: "", TotalTokens: 232328848},
	}, nil
}

// TestGetUsageByOrganization_LabelsTheUnattributedBucket pins that the id-0
// bucket leaves the service named and flagged, and that real organizations
// are untouched. Before this the bucket was {0, ""} and read as a rendering
// bug on every dashboard that listed it.
func TestGetUsageByOrganization_LabelsTheUnattributedBucket(t *testing.T) {
	svc := NewService(unattributedRepo{})
	got, err := svc.GetUsageByOrganization(context.Background(), time.Time{}, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 summaries, got %d", len(got))
	}
	if got[0].Unattributed || got[0].OrganizationName != "Acme" {
		t.Errorf("real org altered: %+v", got[0])
	}
	if !got[1].Unattributed {
		t.Errorf("id-0 bucket not flagged: %+v", got[1])
	}
	if got[1].OrganizationName != UnattributedOrganizationName {
		t.Errorf("id-0 bucket name = %q, want %q", got[1].OrganizationName, UnattributedOrganizationName)
	}
	if got[1].TotalTokens != 232328848 {
		t.Errorf("totals must pass through unchanged, got %d", got[1].TotalTokens)
	}
}
