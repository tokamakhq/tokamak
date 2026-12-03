//go:build windows

package capturestore

import "os"

// Directory fsyncs are no-ops on Windows: a directory handle cannot be
// fsynced there (FlushFileBuffers refuses it), and NTFS journals the
// metadata. Lite runs on Linux; Windows is development only. Variables only
// so tests can record the calls.
var (
	syncRootDir = func(*LocalStore, string) error { return nil }
	syncAbsDir  = func(string) error { return nil }
)

// sameDevice is always true here: the chain then ends at the volume root,
// and the directory syncs it feeds are no-ops on Windows anyway.
func sameDevice(a, b os.FileInfo) bool { return true }

// lockFile is a no-op on Windows (development only): Lite's single core
// process runs on Linux, where the flock holds.
func lockFile(*os.File) error { return nil }

// syncClose fsyncs and closes f (unused for directories on Windows, where
// syncRootDir is a no-op; kept for the path-based implementation).
func syncClose(f *os.File) error {
	serr := f.Sync()
	if cerr := f.Close(); serr == nil {
		serr = cerr
	}
	return serr
}

// openReadFlags: Windows has no FIFOs at a path a key could name.
const openReadFlags = os.O_RDONLY
