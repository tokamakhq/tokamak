//go:build windows

package launcher

// secretOpenFlags: Windows has no FIFOs in the file system and no
// O_NOFOLLOW. secretsInsideDataDir's Lstat check refuses a symlinked
// lite.env or lock, and requireRegular checks the opened file.
const secretOpenFlags = 0

// checkPrivateMode: Windows permission bits do not express owner-only
// access (that is an ACL), so they are not checked.
const checkPrivateMode = false
