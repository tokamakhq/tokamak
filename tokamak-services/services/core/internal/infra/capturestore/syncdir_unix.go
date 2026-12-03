//go:build !windows

package capturestore

import (
	"errors"
	"os"
	"syscall"
)

// Directory fsyncs. Variables only so tests can record the calls.
var (
	// syncRootDir fsyncs one directory under the store root (s.syncDir:
	// on Linux the descriptor-relative O_DIRECTORY|O_NOFOLLOW walk, so a
	// FIFO or link in a directory's place fails at once instead of
	// blocking or redirecting the sync).
	syncRootDir = func(s *LocalStore, dir string) error { return s.syncDir(dir) }
	// syncAbsDir fsyncs a directory outside any root (NewLocal's physical
	// parents), opened O_DIRECTORY|O_NOFOLLOW for the same reason.
	syncAbsDir = func(dir string) error {
		fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			return &os.PathError{Op: "open", Path: dir, Err: err}
		}
		return syncClose(os.NewFile(uintptr(fd), dir))
	}
)

func syncClose(f *os.File) error {
	serr := f.Sync()
	if cerr := f.Close(); serr == nil {
		serr = cerr
	}
	return serr
}

// sameDevice reports whether two directories are on the same filesystem.
func sameDevice(a, b os.FileInfo) bool {
	as, ok1 := a.Sys().(*syscall.Stat_t)
	bs, ok2 := b.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && as.Dev == bs.Dev
}

// lockFile takes an exclusive, non-blocking flock on f; the lock lives as
// long as the descriptor.
func lockFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrStoreLocked
		}
		return err
	}
	return nil
}

// openReadFlags opens an object without blocking on a FIFO or device.
const openReadFlags = os.O_RDONLY | syscall.O_NONBLOCK //nolint:unused // used by the non-Linux fallback in local_other.go
