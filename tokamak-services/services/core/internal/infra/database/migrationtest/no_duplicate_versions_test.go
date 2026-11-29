package migrationtest

import (
	"regexp"
	"testing"

	"tokamak/core/migrations"
)

// TestNoDuplicateMigrationVersions is the guard this branch needed twice.
//
// golang-migrate's `iofs` driver refuses a directory containing two files with
// the same version prefix — `duplicate migration file: ...` — and that refusal
// happens at DRIVER INIT, which `AutoMigrate` performs on every boot. So a
// duplicate version is not a merge inconvenience: core cannot start at all,
// against any database.
//
// It is also invisible to every other check. Both files are valid SQL, both
// compile, the tree builds, and no test touches the pair — the collision only
// exists relative to a sibling that arrived from a different branch. This merge
// train produced two of them:
//
//	000063  analytics_request_dimensions   vs  billing_provider_call_identity
//	000064  retire_usage_rollup_triggers   vs  billing_provider_call_lease
//	000058  org_teams                      vs  widen_usage_cost_precision
//
// A long-lived branch that adds migrations will keep colliding with main as main
// adds its own, and the numbers are chosen by hand. This makes the collision fail
// in CI instead of at the first boot after merge.
func TestNoDuplicateMigrationVersions(t *testing.T) {
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatalf("read the migrations directory: %v", err)
	}
	version := regexp.MustCompile(`^(\d+)_`)
	// version -> the file that claimed it first
	claimed := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := version.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		// Only one direction needs checking; up and down share the version.
		if !regexpUp.MatchString(e.Name()) {
			continue
		}
		if first, dup := claimed[m[1]]; dup {
			t.Errorf("migration version %s is claimed twice: %q and %q.\n"+
				"golang-migrate's iofs driver refuses a duplicate at driver init, which "+
				"AutoMigrate performs on every boot — core cannot start against any "+
				"database until one of these is renumbered to a free slot.",
				m[1], first, e.Name())
			continue
		}
		claimed[m[1]] = e.Name()
	}
}

var regexpUp = regexp.MustCompile(`\.up\.sql$`)
