//go:build linux

package capturestore

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"tokamak/core/internal/domain/capture"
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

// A key longer than PATH_MAX whose components are all valid round-trips:
// Put walks it component by component, and Get falls back to the same walk
// when openat2 reports ENAMETOOLONG.
func TestLongKeyRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newLocal(t)
	parts := []string{"captures"}
	for i := 0; i < 20; i++ {
		parts = append(parts, fmt.Sprintf("%02d-%s", i, strings.Repeat("d", 240)))
	}
	parts = append(parts, "x.json.gz")
	key := strings.Join(parts, "/")
	require.Greater(t, len(key), 4095)

	require.NoError(t, s.Put(ctx, key, []byte("long"), "", ""))
	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "long", string(got))
	r, size, err := s.Open(ctx, key)
	require.NoError(t, err)
	require.EqualValues(t, 4, size)
	require.NoError(t, r.Close())
	require.NoError(t, s.Delete(ctx, key))
	_, err = s.Get(ctx, key)
	require.ErrorIs(t, err, capture.ErrNotFound)
}

// A marked staging directory core cannot write is refused at NewLocal (so
// the local backend is never claimed for it), and nothing is left behind.
// Root ignores directory permissions, so this needs a non-root run.
func TestUnwritableStagingIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions; run as a non-root user")
	}
	dir := t.TempDir()
	s, err := NewLocal(dir, "captures")
	require.NoError(t, err)
	root := s.Root()
	require.NoError(t, s.Close())
	staging := filepath.Join(root, stagingDir)
	require.NoError(t, os.Chmod(staging, 0o500))
	t.Cleanup(func() { _ = os.Chmod(staging, 0o700) })

	_, err = NewLocal(dir, "captures")
	require.ErrorContains(t, err, "staging directory is not writable")
	entries, err := os.ReadDir(staging)
	require.NoError(t, err)
	require.Len(t, entries, 1) // the marker only

	// Writable again: admitted, and the probe leaves nothing behind.
	require.NoError(t, os.Chmod(staging, 0o700))
	s, err = NewLocal(dir, "captures")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	entries, err = os.ReadDir(staging)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}
