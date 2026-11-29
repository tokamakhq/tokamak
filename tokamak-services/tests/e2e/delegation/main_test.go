package delegation_test

import (
	"os"
	"testing"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
)

func TestMain(m *testing.M) { os.Exit(testclient.RunSuite(m)) }
