package infrastructure

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/config"
	"tokamak/core/internal/infra/capturestore"
)

func TestCapturePlatformStoreSelection(t *testing.T) {
	dir := t.TempDir()

	// Local path only: the local store is the platform store on Linux; on
	// any other platform it is refused (ErrLocalStoreUnsupported) and there
	// is no platform store.
	got := capturePlatformStore(&config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures"}, nil, zerolog.Nop())
	if runtime.GOOS == "linux" {
		local, ok := got.(*capturestore.LocalStore)
		require.True(t, ok, "want *LocalStore, got %T", got)
		t.Cleanup(func() { _ = local.Close() }) // release the root before TempDir removes it
		require.Equal(t, "local", local.Bucket())
		require.Equal(t, "captures", local.Prefix())
		require.Same(t, local, capturestore.NewFactory(got, false).Platform())
	} else {
		require.Nil(t, got)
		require.Nil(t, capturestore.NewFactory(got, false).Platform())
	}

	// Both set: the S3 bucket keeps precedence.
	got = capturePlatformStore(&config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures",
		ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak", ArchiveS3SecretAccessKey: "sk"}, nil, zerolog.Nop())
	_, ok := got.(*capturestore.Store)
	require.True(t, ok, "want *Store, got %T", got)

	// A set bucket selects S3 even when incomplete: a missing access key or
	// secret means no platform store, never a fall back to local disk.
	for _, cfg := range []*config.Config{
		{CaptureLocalStoragePath: dir, ArchiveS3Bucket: "b", ArchiveS3SecretAccessKey: "sk"},
		{CaptureLocalStoragePath: dir, ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak"},
		{CaptureLocalStoragePath: dir, ArchiveS3Bucket: "b"},
	} {
		got = capturePlatformStore(cfg, nil, zerolog.Nop())
		require.Nil(t, got, "bucket %q with incomplete credentials must not select local disk", cfg.ArchiveS3Bucket)
		require.Nil(t, capturestore.NewFactory(got, false).Platform())
	}

	// Neither: no platform store (an untyped nil, so Platform() == nil).
	got = capturePlatformStore(&config.Config{}, nil, zerolog.Nop())
	require.Nil(t, got)
	require.Nil(t, capturestore.NewFactory(got, false).Platform())
}

// fakeInventory answers the switch checks.
type fakeInventory struct {
	outside, rows bool
	err           error
	calls         int
}

func (f *fakeInventory) PlatformRecordsOutside(context.Context, string) (bool, error) {
	f.calls++
	return f.outside, f.err
}
func (f *fakeInventory) PlatformRowsExist(context.Context) (bool, error) {
	f.calls++
	return f.rows, f.err
}

func TestCapturePlatformBackendSwitchIsRefused(t *testing.T) {
	s3 := func(dir string) *config.Config {
		return &config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures",
			ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak", ArchiveS3SecretAccessKey: "sk"}
	}
	local := func(dir string) *config.Config {
		return &config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures"}
	}
	// A directory a local store has used (its staging marker exists).
	used := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(used, ".staging"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(used, capturestore.StagingMarkerPath), []byte("x"), 0o600))

	// Plain S3 (no local path): no query at all.
	inv := &fakeInventory{rows: true, outside: true}
	_, ok := capturePlatformStore(s3(""), inv, zerolog.Nop()).(*capturestore.Store)
	require.True(t, ok)
	require.Zero(t, inv.calls)

	// S3 with an unused local path: S3, no query.
	inv = &fakeInventory{rows: true}
	_, ok = capturePlatformStore(s3(t.TempDir()), inv, zerolog.Nop()).(*capturestore.Store)
	require.True(t, ok)
	require.Zero(t, inv.calls)

	// Local -> S3 while rows depend on the platform store: refused.
	require.Nil(t, capturePlatformStore(s3(used), &fakeInventory{rows: true}, zerolog.Nop()))
	// ...and allowed once nothing depends on it.
	_, ok = capturePlatformStore(s3(used), &fakeInventory{}, zerolog.Nop()).(*capturestore.Store)
	require.True(t, ok)
	// An inventory error fails closed.
	require.Nil(t, capturePlatformStore(s3(used), &fakeInventory{err: errors.New("db down")}, zerolog.Nop()))

	// S3 -> local: a platform record from another bucket refuses local disk,
	// and nothing is created.
	fresh := filepath.Join(t.TempDir(), "root")
	require.Nil(t, capturePlatformStore(local(fresh), &fakeInventory{outside: true}, zerolog.Nop()))
	_, err := os.Stat(fresh)
	require.True(t, os.IsNotExist(err))
	// Platform rows with no records to name a bucket (exports, sessions,
	// blocks) and a never-used directory: refused too.
	require.Nil(t, capturePlatformStore(local(fresh), &fakeInventory{rows: true}, zerolog.Nop()))
	require.Nil(t, capturePlatformStore(local(fresh), &fakeInventory{err: errors.New("db down")}, zerolog.Nop()))

	if runtime.GOOS != "linux" {
		return // the local store itself only starts on Linux
	}
	// A fresh install (no platform rows) starts local disk.
	got := capturePlatformStore(local(fresh), &fakeInventory{}, zerolog.Nop())
	ls, ok := got.(*capturestore.LocalStore)
	require.True(t, ok, "%T", got)
	require.NoError(t, ls.Close())
	// The same directory on a later start, with its own rows: still local.
	got = capturePlatformStore(local(fresh), &fakeInventory{rows: true}, zerolog.Nop())
	ls, ok = got.(*capturestore.LocalStore)
	require.True(t, ok, "%T", got)
	require.NoError(t, ls.Close())
}
