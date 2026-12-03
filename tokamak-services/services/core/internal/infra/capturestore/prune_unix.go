//go:build !windows && !linux

package capturestore

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// pruneSupported reports whether Delete prunes emptied directories here.
const pruneSupported = true

// removeEmptyDir removes dir only if it is an empty directory, in one
// directory-only operation: unlinkat(AT_REMOVEDIR) relative to the parent
// opened through the root. A symlink, a file or a non-empty directory that
// took dir's place is refused by the kernel, so there is no window between a
// type check and the removal.
func (s *LocalStore) removeEmptyDir(dir string) bool {
	parent, err := s.dir.Open(filepath.Dir(dir))
	if err != nil {
		return false
	}
	defer parent.Close()
	return unix.Unlinkat(int(parent.Fd()), filepath.Base(dir), unix.AT_REMOVEDIR) == nil
}
