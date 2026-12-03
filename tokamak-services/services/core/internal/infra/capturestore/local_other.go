//go:build !linux

package capturestore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Off Linux the object operations go through the os.Root by path, after an
// Lstat walk that refuses symlink components (noSymlinks). os.Root still
// keeps every lookup inside the store root; the walk and the operation are
// separate steps here, which Linux closes with descriptor-relative calls.

// descriptorRelative is false: NewLocal refuses this implementation outside
// this package's tests (ErrLocalStoreUnsupported).
const descriptorRelative = false

func (s *LocalStore) initPlatform() error { return nil }

// claim makes sure the staging directory is this store's, takes the
// ownership lock and, holding it, unlinks every leftover staging file (an
// earlier process's unpublished Put), whatever its age: only this store
// writes there, and the lock means no other process is writing now.
func (s *LocalStore) claim() error {
	if err := s.ensureStaging(); err != nil {
		return err
	}
	lockPath := filepath.Join(stagingDir, lockName)
	if fi, err := s.dir.Lstat(lockPath); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrStagingNotOwned, lockPath)
	}
	f, err := s.dir.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return err
	}
	entries, err := fs.ReadDir(s.dir.FS(), stagingDir)
	if err == nil {
		for _, e := range entries {
			// Only what Put creates: a regular file named by stagingName.
			// Anything else (the lock, the marker, a directory, a link) is
			// left alone.
			if !e.Type().IsRegular() || !isStagingName(e.Name()) {
				continue
			}
			if err = s.dir.Remove(filepath.Join(stagingDir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				break
			}
			err = nil
		}
	}
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("reclaim staging: %w", err)
	}
	if err := s.probeStaging(); err != nil {
		_ = f.Close()
		return fmt.Errorf("staging directory is not writable: %w", err)
	}
	s.lock = f
	return nil
}

// probeStaging proves Put can stage an object (see local_linux.go).
func (s *LocalStore) probeStaging() error {
	name, err := stagingName()
	if err != nil {
		return err
	}
	f, err := s.createStaged(name)
	if err != nil {
		return err
	}
	_, werr := f.Write([]byte{0})
	serr := f.Sync()
	cerr := f.Close()
	rerr := s.dir.Remove(filepath.Join(stagingDir, name))
	return errors.Join(werr, serr, cerr, rerr)
}

// syncDir fsyncs dir through the root (path-based; see the file comment).
func (s *LocalStore) syncDir(dir string) error {
	f, err := s.dir.Open(dir)
	if err != nil {
		return err
	}
	return syncClose(f)
}

// createStaged creates the staging file name exclusively.
func (s *LocalStore) createStaged(name string) (*os.File, error) {
	return s.dir.OpenFile(filepath.Join(stagingDir, name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

// removeStaged discards an unpublished staging file.
func (s *LocalStore) removeStaged(name string) { _ = s.dir.Remove(filepath.Join(stagingDir, name)) }

// openObject opens rel for reading, refusing a symlink component.
func (s *LocalStore) openObject(rel string) (*os.File, error) {
	if err := s.noSymlinks(rel); err != nil {
		return nil, err
	}
	return s.dir.OpenFile(rel, openReadFlags, 0)
}

// publish renames the staging file name over rel, creating its directories.
func (s *LocalStore) publish(name, rel string) error {
	name = filepath.Join(stagingDir, name)
	dir := filepath.Dir(rel)
	for attempt := 0; ; attempt++ {
		if err := s.noSymlinks(rel); err != nil {
			return err
		}
		if dir != "." {
			if err := s.dir.MkdirAll(dir, 0o700); err != nil {
				return err
			}
		}
		err := s.dir.Rename(name, rel)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) || attempt >= 2 {
			return err
		}
	}
}

// removeObject unlinks rel (absent is an error wrapping os.ErrNotExist).
func (s *LocalStore) removeObject(rel string) error {
	if err := s.noSymlinks(rel); err != nil {
		return err
	}
	return s.dir.Remove(rel)
}

// noSymlinks Lstats each existing component of rel through the root and
// refuses a symlink anywhere in it. A missing component ends the check
// (nothing below it exists yet).
func (s *LocalStore) noSymlinks(rel string) error {
	cur := ""
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		fi, err := s.dir.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlinkPath, filepath.ToSlash(cur))
		}
	}
	return nil
}
