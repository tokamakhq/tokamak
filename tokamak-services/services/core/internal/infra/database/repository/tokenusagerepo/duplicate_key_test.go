package tokenusagerepo

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"

	"tokamak/core/internal/domain/tokenusage"
)

// TestAsDuplicateKey_OnlyMapsTokenUsageIndexes is the guard against telling the
// funnel "already recorded" about a conflict that was not one.
//
// A 23505 raised inside an AFTER INSERT trigger propagates as the error of the
// outer INSERT, and token_usage has two such triggers maintaining the rollups. So
// "Create is the only write" does not prove every 23505 on this statement names a
// token_usage index. If an unrecognised one were mapped, the whole insert would
// have been rolled back while the service reported usage_record_key_conflict and
// pointed an operator at a conflicting row that does not exist.
func TestAsDuplicateKey_OnlyMapsTokenUsageIndexes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		constraint string
		wantMapped bool
	}{
		{"execution id index", "uq_token_usage_execution_id", true},
		{"otlp request id index", "uq_token_usage_otlp_request_id", true},
		{"proxy request id index", "uq_token_usage_proxy_request_id", true},
		{"pre-000059 global index", "idx_token_usage_request_id", true},
		// A conflict from somewhere else in the statement's blast radius.
		{"a rollup table constraint", "token_usage_5min_pkey", false},
		{"an unnamed constraint", "", false},
		{"something entirely unrelated", "users_email_key", false},
	} {
		t.Run("pgx/"+tc.name, func(t *testing.T) {
			in := &pgconn.PgError{Code: uniqueViolation, ConstraintName: tc.constraint}
			got := asDuplicateKey(in)
			if mapped := errors.Is(got, tokenusage.ErrDuplicateKey); mapped != tc.wantMapped {
				t.Fatalf("mapped = %v, want %v (constraint %q)", mapped, tc.wantMapped, tc.constraint)
			}
			// The driver error must stay reachable either way: otlpingest matches the
			// index name in the text.
			if !errors.Is(got, error(in)) {
				t.Error("the driver error was dropped from the chain")
			}
		})

		t.Run("lib-pq/"+tc.name, func(t *testing.T) {
			in := &pq.Error{Code: pq.ErrorCode(uniqueViolation), Constraint: tc.constraint}
			got := asDuplicateKey(in)
			if mapped := errors.Is(got, tokenusage.ErrDuplicateKey); mapped != tc.wantMapped {
				t.Fatalf("mapped = %v, want %v (constraint %q)", mapped, tc.wantMapped, tc.constraint)
			}
		})
	}
}

// TestAsDuplicateKey_IgnoresOtherSQLSTATEs keeps the mapping narrow: only a
// unique violation means the key is taken.
func TestAsDuplicateKey_IgnoresOtherSQLSTATEs(t *testing.T) {
	for _, code := range []string{"23503" /* FK */, "23502" /* not-null */, "40001" /* serialization */} {
		in := &pgconn.PgError{Code: code, ConstraintName: "uq_token_usage_execution_id"}
		if errors.Is(asDuplicateKey(in), tokenusage.ErrDuplicateKey) {
			t.Errorf("SQLSTATE %s must not be read as a duplicate key", code)
		}
	}
}

func TestAsDuplicateKey_PassesThroughNilAndPlainErrors(t *testing.T) {
	if asDuplicateKey(nil) != nil {
		t.Error("nil must stay nil")
	}
	plain := errors.New("connection reset by peer")
	if got := asDuplicateKey(plain); !errors.Is(got, plain) {
		t.Error("a plain error must pass through unchanged")
	}
}
