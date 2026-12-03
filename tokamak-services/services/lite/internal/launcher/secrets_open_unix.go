//go:build unix

package launcher

import "syscall"

// secretOpenFlags are added to every open of lite.env and its lock file:
// O_NOFOLLOW refuses a symlink in the final component, and O_NONBLOCK keeps
// a FIFO or device from blocking the open before the regular-file check.
const secretOpenFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW

// checkPrivateMode: on Unix an existing lite.env must not be readable or
// writable by group or others.
const checkPrivateMode = true
