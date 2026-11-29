// Package boundary_test holds end-to-end coverage for the Platform ->
// Organization access boundary: the wall (platform standing never satisfies an
// org-scoped check), the door through it (audited owner impersonation), and
// org ownership (assign / transfer / recover).
//
// The wiring assertions run against any stack with a seeded admin token. The
// assertions that need a SECOND identity — proving a platform-only operator is
// refused, and that an org's own admin is not — are env-gated so they skip
// loudly rather than pass vacuously as a platform admin.
package boundary_test

import (
	"os"
	"testing"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
)

func TestMain(m *testing.M) { os.Exit(testclient.RunSuite(m)) }
