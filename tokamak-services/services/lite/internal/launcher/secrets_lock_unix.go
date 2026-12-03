//go:build unix

package launcher

import (
	"os"
	"syscall"
)

// tryLock takes an exclusive, non-blocking flock on f. The kernel releases
// it when the descriptor closes or the process exits, so a crash can never
// leave a lock behind.
func tryLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// syncDir fsyncs a directory so entries created or renamed in it are durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: a launcher-managed directory under the data directory
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
