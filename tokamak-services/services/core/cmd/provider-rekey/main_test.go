package main

import (
	"strings"
	"testing"
)

func TestEffectiveWriteKeyValidation(t *testing.T) {
	strong := strings.Repeat("x", 32)
	for _, tc := range []struct {
		name, current, previous string
		rollback, allow, valid  bool
	}{
		{"forward", strong, "old-short", false, false, true},
		{"short-forward", "short", strong, false, false, false},
		{"short-rollback", strong, "old-short", true, false, false},
		{"explicit-legacy-rollback", strong, "old-short", true, true, true},
		{"empty-rollback", strong, "", true, true, false},
		{"misplaced-exception", strong, "short", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write, _, err := selectKeys(tc.current, tc.previous, tc.rollback, tc.allow)
			if (err == nil) != tc.valid {
				t.Fatal("unexpected key validation result")
			}
			if tc.valid && tc.rollback && write != tc.previous {
				t.Fatal("rollback target not selected")
			}
		})
	}
}
