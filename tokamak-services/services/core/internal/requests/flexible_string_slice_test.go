package requests

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestFlexibleStringSliceUnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		payload string
		want    []string
	}{
		{
			name:    "null becomes nil",
			payload: "null",
			want:    nil,
		},
		{
			name:    "array preserves values",
			payload: `["alice","bob"]`,
			want:    []string{"alice", "bob"},
		},
		{
			name:    "string splits on commas",
			payload: `"alice, bob"`,
			want:    []string{"alice", "bob"},
		},
		{
			name:    "array entries can contain comma-delimited values",
			payload: `["alice, bob","carol"]`,
			want:    []string{"alice", "bob", "carol"},
		},
		{
			name:    "empty string becomes nil",
			payload: `""`,
			want:    nil,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got FlexibleStringSlice
			if err := json.Unmarshal([]byte(tt.payload), &got); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual([]string(got), tt.want) {
				t.Fatalf("unexpected values: want %#v got %#v", tt.want, []string(got))
			}
		})
	}
}

func TestFlexibleStringSlicePointerFieldDistinguishesMissingAndEmpty(t *testing.T) {
	t.Parallel()

	type payload struct {
		Values *FlexibleStringSlice `json:"values"`
	}

	var missing payload
	if err := json.Unmarshal([]byte(`{}`), &missing); err != nil {
		t.Fatalf("unexpected error for missing field: %v", err)
	}
	if missing.Values != nil {
		t.Fatalf("expected missing field to stay nil, got %#v", missing.Values)
	}

	var empty payload
	if err := json.Unmarshal([]byte(`{"values":[]}`), &empty); err != nil {
		t.Fatalf("unexpected error for empty array: %v", err)
	}
	if empty.Values == nil {
		t.Fatal("expected empty array to produce a non-nil pointer")
	}
	if got := empty.Values.Values(); got != nil {
		t.Fatalf("expected empty array to normalize to nil slice values, got %#v", got)
	}
}
