//go:build linux

package capturestore

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The openat2 fallback (kernels without it, seccomp) gives the same answers.
func TestOpenObjectWalkFallback(t *testing.T) {
	s := newLocal(t)
	require.NoError(t, s.Put(context.Background(), "captures/org=2/x.json.gz", []byte("org2"), "", ""))
	require.NoError(t, os.Symlink("org=2", filepath.Join(s.Root(), "captures", "org=1")))
	require.NoError(t, os.Symlink("x.json.gz", filepath.Join(s.Root(), "captures", "org=2", "alias.json.gz")))
	const flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW

	f, err := s.openObjectWalk(filepath.FromSlash("captures/org=2/x.json.gz"), flags)
	require.NoError(t, err)
	b, err := io.ReadAll(f)
	require.NoError(t, f.Close())
	require.NoError(t, err)
	require.Equal(t, "org2", string(b))

	for _, rel := range []string{"captures/org=1/x.json.gz", "captures/org=2/alias.json.gz"} {
		_, err := s.openObjectWalk(filepath.FromSlash(rel), flags)
		require.ErrorIs(t, err, ErrSymlinkPath, rel)
	}
	_, err = s.openObjectWalk(filepath.FromSlash("captures/org=3/x.json.gz"), flags)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// The staging directory is pinned at NewLocal: swapping .staging for a link
// afterwards redirects neither temp files nor publication.
func TestStagingIsPinned(t *testing.T) {
	ctx := context.Background()
	s := newLocal(t)
	root := s.Root()
	elsewhere := filepath.Join(root, "elsewhere")
	require.NoError(t, os.Mkdir(elsewhere, 0o700))
	require.NoError(t, os.Rename(filepath.Join(root, stagingDir), filepath.Join(root, "moved")))
	require.NoError(t, os.Symlink("elsewhere", filepath.Join(root, stagingDir)))

	require.NoError(t, s.Put(ctx, "captures/org=1/x.json.gz", []byte("x"), "", ""))
	got, err := s.Get(ctx, "captures/org=1/x.json.gz")
	require.NoError(t, err)
	require.Equal(t, "x", string(got))
	entries, err := os.ReadDir(elsewhere)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing may be staged through the swapped link")
	// The next start refuses the link instead of adopting it.
	require.NoError(t, s.Close())
	_, err = NewLocal(root, "captures")
	require.ErrorIs(t, err, ErrStagingNotOwned)
}

// The ownership lock is the root's: a second store on the same tree is
// refused even after .staging was replaced, and admitted after Close.
func TestOwnershipLockIsOnTheRoot(t *testing.T) {
	dir := t.TempDir()
	s, err := NewLocal(dir, "captures")
	require.NoError(t, err)
	// Replace staging: a fresh marked directory a second process could adopt.
	require.NoError(t, os.Rename(filepath.Join(s.Root(), stagingDir), filepath.Join(s.Root(), "old-staging")))
	_, err = NewLocal(dir, "captures")
	require.ErrorIs(t, err, ErrStoreLocked)
	_, statErr := os.Stat(filepath.Join(s.Root(), stagingDir))
	require.True(t, os.IsNotExist(statErr), "a refused start must not touch staging")
	require.NoError(t, s.Close())
	s, err = NewLocal(dir, "captures")
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

// A FIFO where the durability pass expects a directory fails at once.
func TestDirectorySyncRefusesFIFO(t *testing.T) {
	s := newLocal(t)
	require.NoError(t, os.MkdirAll(filepath.Join(s.Root(), "captures"), 0o700))
	require.NoError(t, unix.Mkfifo(filepath.Join(s.Root(), "captures", "org=1"), 0o600))
	done := make(chan error, 1)
	go func() { done <- s.syncDir(filepath.Join("captures", "org=1")) }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("directory sync blocked on a FIFO")
	}
	// Delete's chain sync of a key under it fails promptly too, never hangs.
	go func() { done <- s.Delete(context.Background(), "captures/org=1/x.json.gz") }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Delete blocked on a FIFO")
	}
}
