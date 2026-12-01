package tokenusagerepo

import (
	"reflect"
	"testing"
)

func TestInternalUserPredicate(t *testing.T) {
	sql, args := internalUserPredicate(nil)
	if sql != " AND (ir.status = 'approved')" || len(args) != 0 {
		t.Fatalf("no domains: got %q %v", sql, args)
	}

	sql, args = internalUserPredicate([]string{" Acme.TEST ", "", "my_corp.test"})
	want := " AND (LOWER(u.email) LIKE ? OR LOWER(u.username) LIKE ? OR LOWER(u.email) LIKE ? OR LOWER(u.username) LIKE ? OR ir.status = 'approved')"
	if sql != want {
		t.Fatalf("sql = %q, want %q", sql, want)
	}
	wantArgs := []interface{}{"%@acme.test", "%@acme.test", `%@my\_corp.test`, `%@my\_corp.test`}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("args = %v, want %v", args, wantArgs)
	}
}
