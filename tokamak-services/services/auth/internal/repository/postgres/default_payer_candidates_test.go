package postgres

import (
	"context"
	"fmt"
	"testing"
)

func TestDefaultPayerCandidatesRequireLiveMembership(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	for index, test := range []struct {
		name          string
		mutation      string
		wantCandidate bool
	}{
		{name: "active", wantCandidate: true},
		{name: "removed membership", mutation: `UPDATE memberships SET deleted_at = now() WHERE organization_id = $1`},
		{name: "invited membership", mutation: `UPDATE memberships SET status = 'invited' WHERE organization_id = $1`},
		{name: "archived organization", mutation: `UPDATE organizations SET archived_at = now() WHERE id = $1`},
		{name: "deleted organization", mutation: `UPDATE organizations SET deleted_at = now() WHERE id = $1`},
	} {
		t.Run(test.name, func(t *testing.T) {
			userID := seedUser(t, store, fmt.Sprintf("default-payer-%d", index), fmt.Sprintf("default-payer-%d@example.invalid", index))
			publicID := fmt.Sprintf("org_%016x", index+101)
			orgID := seedOrgWithPublicID(t, store, publicID, test.name)
			seedMembership(t, store, orgID, userID, "active")
			if test.mutation != "" {
				if _, err := store.db.ExecContext(ctx, test.mutation, orgID); err != nil {
					t.Fatal(err)
				}
			}
			candidates, err := store.ListUserOrganizations(ctx, userID)
			if err != nil {
				t.Fatal(err)
			}
			if !test.wantCandidate {
				if len(candidates) != 0 {
					t.Fatal("inadmissible membership exposed a default payer")
				}
				return
			}
			if len(candidates) != 1 || candidates[0].PublicID != publicID || candidates[0].Active {
				t.Fatal("implicit default must expose exactly the live membership's canonical public ID")
			}
		})
	}
}
