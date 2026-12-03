//go:build linux

package capturestore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// On Linux every object operation resolves its path without following a
// symlink AS PART OF the operation, relative to descriptors pinned on the
// store root, so nothing can be swapped between a check and its use: reads
// use openat2(RESOLVE_NO_SYMLINKS|RESOLVE_BENEATH) (or, on a kernel without
// it, the walk below); Put, Delete and pruning walk the parent directories
// one openat(O_DIRECTORY|O_NOFOLLOW) at a time and then renameat / unlinkat
// relative to the pinned parent.

// pruneSupported reports whether Delete prunes emptied directories here.
const pruneSupported = true

// descriptorRelative: this is the implementation NewLocal admits.
const descriptorRelative = true

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func (s *LocalStore) initPlatform() error {
	f, err := s.dir.Open(".")
	if err != nil {
		return err
	}
	s.rootFD = f
	return nil
}

func (s *LocalStore) rootfd() int { return int(s.rootFD.Fd()) }

func (s *LocalStore) stagingfd() int { return int(s.stagingFD.Fd()) }

// claim makes sure the staging directory is this store's and pins it: after
// ensureStaging (which creates a marked directory or refuses a foreign one),
// .staging is opened ONCE with O_DIRECTORY|O_NOFOLLOW relative to the root
// descriptor, and every later step works relative to that descriptor: the
// marker check, the enumeration and cleanup of an
// earlier process's leftovers, Put's temp files and the source of its
// rename. A .staging swapped for a link or another directory after the
// open cannot redirect any of them.
//
// Ownership is the root's, not staging's: before staging is inspected or
// created, an exclusive flock is taken on the pinned root descriptor and held
// for the store's lifetime (released when Close closes rootFD), so a second
// process on the same object tree is refused whatever has happened to
// .staging.
func (s *LocalStore) claim() error {
	if err := lockFile(s.rootFD); err != nil {
		return err
	}
	if err := s.ensureStaging(); err != nil {
		return err
	}
	sfd, err := unix.Openat(s.rootfd(), stagingDir, dirFlags, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return ErrStagingNotOwned
		}
		return &os.PathError{Op: "openat", Path: stagingDir, Err: err}
	}
	staging := os.NewFile(uintptr(sfd), filepath.Join(s.root, stagingDir))
	ok := false
	defer func() {
		if !ok {
			_ = staging.Close()
		}
	}()
	var st unix.Stat_t
	if err := unix.Fstatat(sfd, markerName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return ErrStagingNotOwned
	}
	if err := reclaimStaging(sfd); err != nil {
		return fmt.Errorf("reclaim staging: %w", err)
	}
	if err := probeStaging(sfd); err != nil {
		return fmt.Errorf("staging directory is not writable: %w", err)
	}
	s.stagingFD, ok = staging, true
	return nil
}

// probeStaging proves Put can stage an object before the store is admitted
// (and its backend claimed): it creates an exclusive file through the pinned
// staging descriptor, fsyncs it and removes it. Readability alone would admit
// a marked staging directory core cannot write (wrong owner, read-only
// mount, full disk), where every Put would then fail. The probe is named
// like a staging file, so if the process dies mid-probe the next start's
// recovery removes it.
func probeStaging(sfd int) error {
	name, err := stagingName()
	if err != nil {
		return err
	}
	fd, err := unix.Openat(sfd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return &os.PathError{Op: "openat", Path: filepath.Join(stagingDir, name), Err: err}
	}
	_, werr := unix.Write(fd, []byte{0})
	serr := unix.Fsync(fd)
	cerr := unix.Close(fd)
	uerr := unix.Unlinkat(sfd, name, 0)
	for _, e := range []error{werr, serr, cerr, uerr} {
		if e != nil {
			return &os.PathError{Op: "probe", Path: filepath.Join(stagingDir, name), Err: e}
		}
	}
	return nil
}

// reclaimStaging unlinks, relative to the pinned staging descriptor, every
// regular file named like a staging file (an earlier process's unpublished
// Put). Anything else is left alone.
func reclaimStaging(sfd int) error {
	dfd, err := unix.Openat(sfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(dfd), stagingDir) // its own descriptor: its own read offset
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !isStagingName(e.Name()) {
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(sfd, e.Name(), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		if err := unix.Unlinkat(sfd, e.Name(), 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	}
	return nil
}

// createStaged creates the staging file name exclusively, relative to the
// pinned staging descriptor.
func (s *LocalStore) createStaged(name string) (*os.File, error) {
	fd, err := unix.Openat(s.stagingfd(), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: filepath.Join(stagingDir, name), Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(s.root, stagingDir, name)), nil
}

// removeStaged discards an unpublished staging file.
func (s *LocalStore) removeStaged(name string) { _ = unix.Unlinkat(s.stagingfd(), name, 0) }

// pathErr classifies a failed lookup of name under parent: a symlink is
// ErrSymlinkPath, anything else is returned as is (ENOENT satisfies
// os.ErrNotExist).
func pathErr(parent int, name, at string, err error) error {
	if errors.Is(err, unix.ELOOP) {
		return fmt.Errorf("%w: %s", ErrSymlinkPath, at)
	}
	if errors.Is(err, unix.ENOTDIR) {
		var st unix.Stat_t
		if unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("%w: %s", ErrSymlinkPath, at)
		}
	}
	return &os.PathError{Op: "openat", Path: at, Err: err}
}

// openDir opens dir (relative, "." for the root) one component at a time,
// never following a symlink, creating missing components when create is
// set. The caller closes the returned descriptor.
func (s *LocalStore) openDir(dir string, create bool) (int, error) {
	fd, err := unix.Openat(s.rootfd(), ".", dirFlags, 0)
	if err != nil {
		return -1, err
	}
	if dir == "." || dir == "" {
		return fd, nil
	}
	at := ""
	for _, c := range strings.Split(dir, "/") {
		at = filepath.Join(at, c)
		nfd, err := unix.Openat(fd, c, dirFlags, 0)
		if errors.Is(err, unix.ENOENT) && create {
			if merr := unix.Mkdirat(fd, c, 0o700); merr != nil && !errors.Is(merr, unix.EEXIST) {
				_ = unix.Close(fd)
				return -1, &os.PathError{Op: "mkdirat", Path: at, Err: merr}
			}
			nfd, err = unix.Openat(fd, c, dirFlags, 0)
		}
		if err != nil {
			err = pathErr(fd, c, at, err)
			_ = unix.Close(fd)
			return -1, err
		}
		_ = unix.Close(fd)
		fd = nfd
	}
	return fd, nil
}

// openObject opens rel for reading without following any symlink and
// without blocking (a FIFO is then refused by the caller's type check).
func (s *LocalStore) openObject(rel string) (*os.File, error) {
	const flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW
	how := &unix.OpenHow{Flags: flags, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS}
	for attempt := 0; ; attempt++ {
		fd, err := unix.Openat2(s.rootfd(), rel, how)
		switch {
		case err == nil:
			return os.NewFile(uintptr(fd), filepath.Join(s.root, rel)), nil
		case errors.Is(err, unix.EAGAIN) && attempt < 3: // a concurrent rename raced the lookup
			continue
		case errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENAMETOOLONG):
			// No openat2 (kernel before 5.6, or a seccomp filter), or a key
			// longer than one syscall's pathname limit (PATH_MAX) although
			// every component is valid, as Put allows: the same guarantee
			// from the pinned, no-follow directory walk, one component per
			// call.
			return s.openObjectWalk(rel, flags)
		case errors.Is(err, unix.ELOOP):
			return nil, fmt.Errorf("%w: %s", ErrSymlinkPath, filepath.ToSlash(rel))
		case errors.Is(err, unix.EXDEV):
			return nil, fmt.Errorf("%w: %s", ErrInvalidKey, filepath.ToSlash(rel))
		default:
			return nil, &os.PathError{Op: "openat2", Path: rel, Err: err}
		}
	}
}

func (s *LocalStore) openObjectWalk(rel string, flags int) (*os.File, error) {
	pfd, err := s.openDir(filepath.Dir(rel), false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(pfd)
	base := filepath.Base(rel)
	fd, err := unix.Openat(pfd, base, flags, 0)
	if err != nil {
		return nil, pathErr(pfd, base, rel, err)
	}
	return os.NewFile(uintptr(fd), filepath.Join(s.root, rel)), nil
}

// publish renames the staging file name over rel: from the pinned staging
// descriptor to the target's pinned no-follow parent; renameat replaces the
// final entry itself.
func (s *LocalStore) publish(name, rel string) error {
	pfd, err := s.openDir(filepath.Dir(rel), true)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	if err := unix.Renameat(s.stagingfd(), name, pfd, filepath.Base(rel)); err != nil {
		return &os.PathError{Op: "renameat", Path: rel, Err: err}
	}
	return nil
}

// removeObject unlinks rel relative to its pinned parent; a symlink at the
// key is refused, a missing key wraps os.ErrNotExist.
func (s *LocalStore) removeObject(rel string) error {
	pfd, err := s.openDir(filepath.Dir(rel), false)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	base := filepath.Base(rel)
	var st unix.Stat_t
	if err := unix.Fstatat(pfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "fstatat", Path: rel, Err: err}
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("%w: %s", ErrSymlinkPath, filepath.ToSlash(rel))
	}
	// unlinkat without AT_REMOVEDIR refuses a directory; the entry is the
	// one in the pinned parent, so a link swapped in after the Fstatat is
	// unlinked itself, never followed.
	if err := unix.Unlinkat(pfd, base, 0); err != nil {
		return &os.PathError{Op: "unlinkat", Path: rel, Err: err}
	}
	return nil
}

// syncDir fsyncs dir (relative, "." for the root), opened through the
// pinned no-follow directory walk: a missing component is an error wrapping
// os.ErrNotExist, a link or non-directory (a FIFO, say) fails without
// blocking.
func (s *LocalStore) syncDir(dir string) error {
	fd, err := s.openDir(dir, false)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Fsync(fd); err != nil {
		return &os.PathError{Op: "fsync", Path: dir, Err: err}
	}
	return nil
}

// removeEmptyDir removes dir only if it is an empty directory, in one
// directory-only operation relative to its pinned no-follow parent.
func (s *LocalStore) removeEmptyDir(dir string) bool {
	pfd, err := s.openDir(filepath.Dir(dir), false)
	if err != nil {
		return false
	}
	defer unix.Close(pfd)
	return unix.Unlinkat(pfd, filepath.Base(dir), unix.AT_REMOVEDIR) == nil
}
