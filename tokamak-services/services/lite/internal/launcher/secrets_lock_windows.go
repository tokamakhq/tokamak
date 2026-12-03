//go:build windows

package launcher

import (
	"os"
	"syscall"
	"unsafe"
)

// Windows is a development and test platform only; the image is Linux.

var procLockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

const (
	lockfileFailImmediately = 0x1
	lockfileExclusiveLock   = 0x2
)

// syncDir is a no-op: Windows cannot fsync a directory handle, and Windows
// is not a deployment target.
func syncDir(string) error { return nil }

// tryLock takes an exclusive, non-blocking LockFileEx lock on the first byte
// of f. Windows releases it when the handle closes or the process exits.
func tryLock(f *os.File) error {
	var ol syscall.Overlapped
	r, _, err := procLockFileEx.Call(f.Fd(), lockfileExclusiveLock|lockfileFailImmediately, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r == 0 {
		return err
	}
	return nil
}
