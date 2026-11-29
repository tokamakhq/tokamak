package platformerrors

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestNewError_DefaultUUIDIsRealUUID(t *testing.T) {
	// When a caller passes "" for customUUID, NewError used to set the literal
	// "auto-generated-uuid" — making error responses uncorrelatable to a call
	// site. The fix is uuid.NewString(); guard the contract.
	err := NewError(context.Background(), LayerRepository, ErrorTypeInternal, "x", nil, "")
	if err.UUID == "" || err.UUID == placeholderUUID {
		t.Fatalf("default UUID must be a freshly-generated string, got %q", err.UUID)
	}
	if _, parseErr := uuid.Parse(err.UUID); parseErr != nil {
		t.Fatalf("default UUID is not a valid uuid: %q (%v)", err.UUID, parseErr)
	}
}

func TestNewError_PreservesCustomUUID(t *testing.T) {
	custom := "11111111-2222-3333-4444-555555555555"
	err := NewError(context.Background(), LayerRepository, ErrorTypeInternal, "x", nil, custom)
	if err.UUID != custom {
		t.Fatalf("custom UUID should be preserved, got %q want %q", err.UUID, custom)
	}
}

func TestAsErrorWithUUID_ReplacesPlaceholderOnWrap(t *testing.T) {
	// A wrapped PlatformError that still carries the legacy placeholder
	// (e.g. an error in flight from a deploy that crossed the change) should
	// be replaced with the explicit uuid passed to AsErrorWithUUID.
	inner := &PlatformError{UUID: placeholderUUID, Type: ErrorTypeInternal, Message: "deep"}
	want := "abcdef00-1111-2222-3333-444444444444"
	wrapped := AsErrorWithUUID(context.Background(), LayerRepository, inner, "wrap", want)
	if wrapped.UUID != want {
		t.Fatalf("wrapped UUID should override placeholder, got %q want %q", wrapped.UUID, want)
	}
}

func TestAsErrorWithUUID_KeepsRealInnerUUID(t *testing.T) {
	innerUUID := "deadbeef-dead-beef-dead-beefdeadbeef"
	inner := &PlatformError{UUID: innerUUID, Type: ErrorTypeInternal, Message: "deep"}
	wrapped := AsErrorWithUUID(context.Background(), LayerRepository, inner, "wrap", "ignored")
	if wrapped.UUID != innerUUID {
		t.Fatalf("real inner UUID should win over the wrap UUID, got %q", wrapped.UUID)
	}
}

func TestNewError_NoLiteralPlaceholderInOutput(t *testing.T) {
	// Belt-and-braces: the literal "auto-generated-uuid" must not appear in
	// any default-UUID output. Catches accidental regression of the const.
	for i := 0; i < 100; i++ {
		err := NewError(context.Background(), LayerRepository, ErrorTypeInternal, "x", nil, "")
		if strings.Contains(err.UUID, "auto-generated-uuid") {
			t.Fatalf("default UUID must not contain the literal placeholder, got %q", err.UUID)
		}
	}
}

func TestClassifyDBError(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType ErrorType
		wantMsg  string
		wantOK   bool
	}{
		{
			name:     "nil error falls through to generic",
			err:      nil,
			wantType: ErrorTypeInternal,
			wantMsg:  "",
			wantOK:   false,
		},
		{
			name:     "non-pg error falls through",
			err:      errors.New("some random error"),
			wantType: ErrorTypeInternal,
			wantMsg:  "",
			wantOK:   false,
		},
		{
			name:     "22001 string_data_right_truncation -> Validation",
			err:      &pgconn.PgError{Code: "22001"},
			wantType: ErrorTypeValidation,
			wantMsg:  "value too long for the field",
			wantOK:   true,
		},
		{
			name:     "23505 unique_violation -> Conflict",
			err:      &pgconn.PgError{Code: "23505"},
			wantType: ErrorTypeConflict,
			wantMsg:  "value conflicts with an existing record",
			wantOK:   true,
		},
		{
			name:     "23503 INSERT missing parent (default Detail) -> Validation",
			err:      &pgconn.PgError{Code: "23503", Detail: "Key (status_id)=(99999) is not present in table \"pm_issue_statuses\"."},
			wantType: ErrorTypeValidation,
			wantMsg:  "referenced record does not exist",
			wantOK:   true,
		},
		{
			name:     "23503 DELETE still referenced -> Conflict",
			err:      &pgconn.PgError{Code: "23503", Detail: "Key (id)=(46) is still referenced from table \"pm_issues\"."},
			wantType: ErrorTypeConflict,
			wantMsg:  "record is still referenced by other records",
			wantOK:   true,
		},
		{
			name:     "23503 with empty Detail (localized away) -> Validation safety floor",
			err:      &pgconn.PgError{Code: "23503"},
			wantType: ErrorTypeValidation,
			wantMsg:  "referenced record does not exist",
			wantOK:   true,
		},
		{
			name:     "23502 not_null_violation -> Validation",
			err:      &pgconn.PgError{Code: "23502"},
			wantType: ErrorTypeValidation,
			wantMsg:  "required field is missing",
			wantOK:   true,
		},
		{
			name:     "23514 check_violation -> Validation",
			err:      &pgconn.PgError{Code: "23514"},
			wantType: ErrorTypeValidation,
			wantMsg:  "value violates a database check constraint",
			wantOK:   true,
		},
		{
			name:     "unknown SQLSTATE falls through",
			err:      &pgconn.PgError{Code: "42P01"},
			wantType: ErrorTypeInternal,
			wantMsg:  "",
			wantOK:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotType, gotMsg, gotOK := classifyDBError(tc.err)
			if gotType != tc.wantType {
				t.Errorf("type: want %q, got %q", tc.wantType, gotType)
			}
			if gotMsg != tc.wantMsg {
				t.Errorf("msg: want %q, got %q", tc.wantMsg, gotMsg)
			}
			if gotOK != tc.wantOK {
				t.Errorf("ok: want %v, got %v", tc.wantOK, gotOK)
			}
		})
	}
}
