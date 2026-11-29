package database

import (
	"io/fs"
	"testing"
	"testing/fstest"
)

// coreLikeSet mirrors the shape that produced the incident: a contiguous run
// followed by the retired gaps 000070, 000072 and 000073.
func coreLikeSet(t *testing.T) []uint {
	t.Helper()
	base := fstest.MapFS{
		"000069_access_policies.up.sql":                {},
		"000069_access_policies.down.sql":              {},
		"000071_partition_token_usage.up.sql":          {},
		"000071_partition_token_usage.down.sql":        {},
		"000074_billing_provider_call_identity.up.sql": {},
		"000075_billing_provider_call_lease.up.sql":    {},
		"migrations.go": {},
		"README":        {},
	}
	entries, err := fs.ReadDir(base, ".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	return migrationVersions(entries)
}

func TestMigrationVersions_DedupesAndSorts(t *testing.T) {
	got := coreLikeSet(t)
	want := []uint{69, 71, 74, 75}
	if len(got) != len(want) {
		t.Fatalf("migrationVersions() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("migrationVersions() = %v, want %v", got, want)
		}
	}
}

// TestPreviousMigrationVersion_SkipsGaps is the regression test for the dev
// outage. A migration failed at 000074, leaving the database dirty at 74. The
// old recovery computed 74-1 = 73 — a retired number with no file — and every
// boot after that died on "no migration found for version 73". The recovery
// must land on 000071, the newest version that actually exists below 74.
func TestPreviousMigrationVersion_SkipsGaps(t *testing.T) {
	versions := coreLikeSet(t)

	for _, tc := range []struct {
		name   string
		target uint
		want   uint
		wantOK bool
	}{
		{"dirty at 74 recovers to 71, not 73", 74, 71, true},
		{"target absent from the set still resolves", 73, 71, true},
		{"target absent inside a gap resolves down", 70, 69, true},
		{"lowest version has nothing below it", 69, 0, false},
		{"below everything", 1, 0, false},
		{"above everything", 999, 75, true},
	} {
		got, ok := previousMigrationVersion(versions, tc.target)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("%s: previousMigrationVersion(%d) = (%d, %v), want (%d, %v)",
				tc.name, tc.target, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestNextMigrationVersion(t *testing.T) {
	versions := coreLikeSet(t)
	for _, tc := range []struct {
		target uint
		want   uint
		wantOK bool
	}{
		{69, 71, true},
		{73, 74, true},
		{75, 0, false},
	} {
		got, ok := nextMigrationVersion(versions, tc.target)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("nextMigrationVersion(%d) = (%d, %v), want (%d, %v)",
				tc.target, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestHasMigrationVersion(t *testing.T) {
	versions := coreLikeSet(t)
	if !hasMigrationVersion(versions, 71) {
		t.Error("hasMigrationVersion(71) = false, want true")
	}
	// 73 is the number dev's pointer was stuck on: recorded, but with no file.
	if hasMigrationVersion(versions, 73) {
		t.Error("hasMigrationVersion(73) = true, want false — 73 is a retired gap")
	}
}

func TestFormatMigrationVersion(t *testing.T) {
	if got := formatMigrationVersion(71, true); got != "000071" {
		t.Errorf("formatMigrationVersion(71, true) = %q, want %q", got, "000071")
	}
	if got := formatMigrationVersion(0, false); got != "none" {
		t.Errorf("formatMigrationVersion(0, false) = %q, want %q", got, "none")
	}
}
