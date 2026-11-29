package postgres

import (
	"fmt"
	"testing"

	"tokamak/contract/serviceaccount"
)

func TestServicePrincipalNamesIncludesInactiveAndRetainsIdentity(t *testing.T) {
	store := openTestStore(t)
	_, err := store.db.ExecContext(ctx(), `INSERT INTO organizations (id, public_id, slug, name)
VALUES (901, 'org_names_one', 'names-one', 'Names One'), (902, 'org_names_two', 'names-two', 'Names Two')`)
	if err != nil {
		t.Fatal(err)
	}
	mustUser(t, store, "human-name", "human@example.test")
	ids := make([]uint, 0, serviceaccount.NamePageSize+1)
	for index := 0; index <= serviceaccount.NamePageSize; index++ {
		var id uint
		name := fmt.Sprintf("agent-%03d", index)
		publicID := fmt.Sprintf("sa_%020d", index+1)
		err := store.db.QueryRowContext(ctx(), `INSERT INTO users
(auth_provider, issuer, subject, name, principal_kind)
VALUES ('service_account', 'agent-name-test', $1, 'stale-name', 'service') RETURNING id`, publicID).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.db.ExecContext(ctx(), `INSERT INTO service_accounts
(public_id, name, organization_id, principal_user_id, disabled_at, deleted_at)
VALUES ($1, $2, $3, $4, CASE WHEN $5 THEN now() END, CASE WHEN $6 THEN now() END)`, publicID, name, 901+index%2, id, index == 0, index == 1)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	first, err := store.ServicePrincipalNames(ctx(), 0)
	if err != nil || len(first) != serviceaccount.NamePageSize {
		t.Fatalf("first page length=%d err=%v", len(first), err)
	}
	for index, row := range first {
		if row.UserID != ids[index] || row.Name != fmt.Sprintf("agent-%03d", index) {
			t.Fatalf("unexpected principal at %d: %+v", index, row)
		}
		// Core checks a budget's target agent against these two fields.
		if row.OrganizationID != uint(901+index%2) || row.Deleted != (index == 1) {
			t.Fatalf("unexpected organization or deletion at %d: %+v", index, row)
		}
	}
	second, err := store.ServicePrincipalNames(ctx(), first[len(first)-1].UserID)
	if err != nil || len(second) != 1 || second[0].UserID != ids[100] || second[0].Name != "agent-100" {
		t.Fatalf("second page=%+v err=%v", second, err)
	}
	empty, err := store.ServicePrincipalNames(ctx(), ids[100])
	if err != nil || len(empty) != 0 {
		t.Fatalf("final page=%+v err=%v", empty, err)
	}
}
