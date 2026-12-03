package capturestore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/capture"
)

func newLocal(t *testing.T) *LocalStore {
	t.Helper()
	s, err := NewLocal(t.TempDir(), "/captures/")
	require.NoError(t, err)
	return s
}

func TestLocalStoreRoundTripNestedKeys(t *testing.T) {
	ctx := context.Background()
	s := newLocal(t)
	require.Equal(t, "local", s.Bucket())
	require.Equal(t, "captures", s.Prefix())

	key := capture.ObjectKey(s.Prefix(), 7, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "exec_1")
	require.NoError(t, s.Put(ctx, key, []byte("one"), "application/json", "gzip"))
	got, err := s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []byte("one"), got)

	// Overwrite is atomic and leaves no temp files behind.
	require.NoError(t, s.Put(ctx, key, []byte("two"), "", ""))
	got, err = s.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []byte("two"), got)
	entries, err := os.ReadDir(filepath.Dir(filepath.Join(s.Root(), filepath.FromSlash(key))))
	require.NoError(t, err)
	require.Len(t, entries, 1)

	block := capture.BlockKey(s.Prefix(), 7, "ab"+"cdef0123")
	require.NoError(t, s.Put(ctx, block, []byte("blk"), "application/gzip", ""))
	got, err = s.Get(ctx, block)
	require.NoError(t, err)
	require.Equal(t, []byte("blk"), got)
}

func TestLocalStoreMissingAndDelete(t *testing.T) {
	ctx := context.Background()
	s := newLocal(t)

	_, err := s.Get(ctx, "captures/org=1/missing.json.gz")
	require.ErrorIs(t, err, capture.ErrNotFound)
	require.NoError(t, s.Delete(ctx, "captures/org=1/missing.json.gz"))

	key := "captures/org=1/dt=2026-01-02/hour=03/x.json.gz"
	require.NoError(t, s.Put(ctx, key, []byte("x"), "", ""))
	require.NoError(t, s.Delete(ctx, key))
	_, err = s.Get(ctx, key)
	require.ErrorIs(t, err, capture.ErrNotFound)
	// Emptied directories are pruned; the root stays.
	_, err = os.Stat(filepath.Join(s.Root(), "captures"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(s.Root())
	require.NoError(t, err)
	// A later Put recreates the tree.
	require.NoError(t, s.Put(ctx, key, []byte("y"), "", ""))
}

func TestLocalStoreRefusesTraversal(t *testing.T) {
	ctx := context.Background()
	s := newLocal(t)
	for _, key := range []string{"", "../x", "/abs", "a/../../x", "a/../b", `a\b`, `..\x`, "a\x00b", "."} {
		require.ErrorIs(t, s.Put(ctx, key, []byte("x"), "", ""), ErrInvalidKey, key)
		_, err := s.Get(ctx, key)
		require.ErrorIs(t, err, ErrInvalidKey, key)
		require.ErrorIs(t, s.Delete(ctx, key), ErrInvalidKey, key)
	}
	// Nothing was written outside (or inside) the root.
	entries, err := os.ReadDir(filepath.Dir(s.Root()))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestLocalStorePresignUnsupported(t *testing.T) {
	url, err := newLocal(t).Presign(context.Background(), "captures/x", time.Minute)
	require.Empty(t, url)
	require.ErrorIs(t, err, ErrPresignUnsupported)
}

func TestNewLocalRequiresPath(t *testing.T) {
	_, err := NewLocal("  ", "captures")
	require.Error(t, err)
}

func TestFactoryPlatformLocal(t *testing.T) {
	s := newLocal(t)
	require.Same(t, s, NewFactory(s, false).Platform())
	// Typed nils read as no platform store.
	require.Nil(t, NewFactory((*LocalStore)(nil), false).Platform())
	require.Nil(t, NewFactory((*Store)(nil), false).Platform())
	require.Nil(t, NewFactory(nil, false).Platform())
}
