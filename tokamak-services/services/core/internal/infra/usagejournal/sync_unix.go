//go:build !windows

package usagejournal

import "os"

func syncDirectory(path string) error {
	f, err := os.Open(path) //nolint:gosec // path is the journal's own directory, set at construction
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
