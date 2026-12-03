//go:build unix

package launcher

import (
	"os"
	"syscall"
)

// openFlags opens static files without blocking on FIFOs or devices; the
// caller then requires a regular file.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK
