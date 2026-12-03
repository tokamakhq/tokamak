package capturestore

import (
	"os"
	"testing"
)

// TestMain admits the path-based implementation for this package's own
// tests, so they still run on a non-Linux development machine. Production
// NewLocal refuses it (ErrLocalStoreUnsupported).
func TestMain(m *testing.M) {
	allowPathBasedStore = true
	os.Exit(m.Run())
}
