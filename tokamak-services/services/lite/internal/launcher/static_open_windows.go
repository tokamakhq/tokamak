//go:build windows

package launcher

import "os"

// openFlags: Windows has no FIFOs in the file system; a plain read-only open.
const openFlags = os.O_RDONLY
