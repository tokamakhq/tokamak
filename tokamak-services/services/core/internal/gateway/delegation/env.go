package delegation

import "os"

// envOf is a thin wrapper around os.Getenv kept in its own file so
// tests can shadow it via build tags if a need arises.
func envOf(name string) string {
	return os.Getenv(name)
}
