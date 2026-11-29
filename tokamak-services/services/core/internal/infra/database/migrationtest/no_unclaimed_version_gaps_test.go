package migrationtest

import (
	"regexp"
	"sort"
	"strconv"
	"testing"

	"tokamak/core/migrations"
)

// retiredVersions are version numbers that were once claimed by a branch,
// applied to at least one real database under that number, and then vacated
// when the branch was renumbered before merging. They must never be reused.
//
// A vacated number is not a free slot. It is a number some database may still
// have recorded, and a new migration landing on it would claim a version that
// database believes it has already applied - so the new migration would never
// run there, while the code that depends on it ships regardless.
//
// The chain was squashed into 000001_baseline for the open-source release, so
// the numbers retired in the old chain (70, 72, 73, 133) no longer exist
// anywhere; the list starts empty again.
var retiredVersions = map[uint]string{}

// reservedVersions are numbers an OPEN pull request has claimed but main does
// not carry yet. Unlike a retired number, a reserved one is expected to be
// filled: the claiming branch lands its files on it. Declaring it keeps this
// guard honest in the meantime (the gap is known and owned, not incidental).
// Remove an entry once its files are on main; if the claiming branch is
// renumbered or abandoned instead, whichever branch merges second renumbers
// above the highest version on main.
var reservedVersions = map[uint]string{}

// TestNoUnclaimedVersionGaps is the guard for the failure that took dev down.
//
// WHAT HAPPENED. A development database had applied up to 000069. The billing migrations then
// merged to main numbered 000059-000062 and 000065 - BELOW that watermark.
// golang-migrate's Up() applies only versions strictly greater than the
// recorded one, so on that database those five never ran, while the code that needs their
// tables shipped. The next deploy reached 000074, which ALTERs a table 000060
// was supposed to create, and failed. The dirty recovery then forced
// version-1 = 000073 - a gap - and every boot after that died on "no migration
// found for version 73" until the database was repaired by hand.
//
// WHY THE EXISTING GUARDS MISS IT. TestNoDuplicateMigrationVersions catches two
// files claiming one number; it cannot see a file claiming a number that is
// merely free. And the migration-test harness starts from an empty schema,
// where every version is reachable in order - a green suite over a schema no
// deployment has.
//
// THE INVARIANT. Every version between the lowest and highest in the tree must
// either have a migration file or be listed in retiredVersions. That makes gaps
// declared rather than incidental, with two consequences: a branch reaching for
// a vacated number fails here instead of silently no-opping in production, and
// anyone who vacates a number has to come here and state whether a live
// database is sitting on it.
func TestNoUnclaimedVersionGaps(t *testing.T) {
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatalf("read the migrations directory: %v", err)
	}

	versionRE := regexp.MustCompile(`^(\d+)_`)
	present := map[uint]string{}
	for _, e := range entries {
		if e.IsDir() || !regexpUp.MatchString(e.Name()) {
			continue
		}
		m := versionRE.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		parsed, convErr := strconv.ParseUint(m[1], 10, 64)
		if convErr != nil {
			t.Fatalf("migration %q has an unparseable version prefix: %v", e.Name(), convErr)
		}
		present[uint(parsed)] = e.Name()
	}
	if len(present) == 0 {
		t.Fatal("no migrations found; the embed pattern is broken")
	}

	all := make([]uint, 0, len(present))
	for v := range present {
		all = append(all, v)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	lowest, highest := all[0], all[len(all)-1]

	// A retired number must stay vacant.
	for v, why := range retiredVersions {
		if name, taken := present[v]; taken {
			t.Errorf("migration version %06d is retired but %q claims it.\n"+
				"Retired because: %s.\n"+
				"Renumber to the next free version above %06d - a retired number may still "+
				"be the recorded version of a live database, where this migration would "+
				"never run.", v, name, why, highest)
		}
	}

	// Every number in range must be accounted for, one way or the other.
	for v := lowest; v <= highest; v++ {
		if _, taken := present[v]; taken {
			continue
		}
		if _, retired := retiredVersions[v]; retired {
			continue
		}
		if _, reserved := reservedVersions[v]; reserved {
			continue
		}
		t.Errorf("migration version %06d is missing and is not listed in retiredVersions.\n"+
			"An undeclared gap is a trap: it looks like a free slot, but if any database "+
			"has a recorded version at or above it, a migration placed here never runs "+
			"there. If this number was vacated, add it to retiredVersions with the reason. "+
			"If a file was deleted by accident, restore it.", v)
	}
}
