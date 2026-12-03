//go:build windows

package capturestore

// pruneSupported reports whether Delete prunes emptied directories here.
const pruneSupported = false

// removeEmptyDir never prunes on Windows (development only): there is no
// directory-only removal relative to an opened parent, and a general Remove
// could unlink a link or file that replaced the directory. Empty
// directories are left behind.
func (s *LocalStore) removeEmptyDir(string) bool { return false }
