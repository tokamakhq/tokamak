package infrastructure

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/capture"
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

// fakeRecord is an in-memory capture_platform_backend: the first claim
// records (s3 when legacy platform rows exist), later claims read back.
type fakeRecord struct {
	mu       sync.Mutex
	recorded string
	legacy   bool
	err      error
	claims   int
}

func (f *fakeRecord) PlatformBackend(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	if f.recorded == "" && f.legacy {
		return capturestore.BackendS3, nil // as a claim would settle it
	}
	return f.recorded, nil
}

func (f *fakeRecord) ClaimPlatformBackend(_ context.Context, configured string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if f.err != nil {
		return "", f.err
	}
	if f.recorded == "" {
		f.recorded = configured
		if f.legacy {
			f.recorded = capturestore.BackendS3
		}
	}
	return f.recorded, nil
}

func TestCapturePlatformBackendRecord(t *testing.T) {
	s3 := func(dir string) *config.Config {
		return &config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures",
			ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak", ArchiveS3SecretAccessKey: "sk"}
	}
	local := func(dir string) *config.Config {
		return &config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures"}
	}
	isS3 := func(s capture.ObjectStore) bool { _, ok := s.(*capturestore.Store); return ok }

	// Local recorded, the local path no longer configured at all: S3 refused.
	require.Nil(t, capturePlatformStore(s3(""), &fakeRecord{recorded: capturestore.BackendLocal}, zerolog.Nop()))

	// An upgrade (legacy platform rows, no record) claims s3 at startup: S3
	// starts, and local disk is refused with nothing created.
	rec := &fakeRecord{legacy: true}
	require.True(t, isS3(capturePlatformStore(s3(""), rec, zerolog.Nop())))
	require.Equal(t, capturestore.BackendS3, rec.recorded)
	fresh := filepath.Join(t.TempDir(), "root")
	require.Nil(t, capturePlatformStore(local(fresh), &fakeRecord{legacy: true}, zerolog.Nop()))
	require.Nil(t, capturePlatformStore(local(fresh), &fakeRecord{recorded: capturestore.BackendS3}, zerolog.Nop()))
	_, err := os.Stat(fresh)
	require.True(t, os.IsNotExist(err))

	// Errors fail closed.
	require.Nil(t, capturePlatformStore(s3(""), &fakeRecord{err: errors.New("db down")}, zerolog.Nop()))

	// The owner is claimed at startup, before the store is returned: a fresh
	// S3 install records s3 immediately.
	rec = &fakeRecord{}
	require.True(t, isS3(capturePlatformStore(s3(""), rec, zerolog.Nop())))
	require.Equal(t, capturestore.BackendS3, rec.recorded)
	// A restart with a stale local directory still configured starts S3.
	require.True(t, isS3(capturePlatformStore(s3(t.TempDir()), rec, zerolog.Nop())))

	if runtime.GOOS == "linux" {
		rec = &fakeRecord{}
		got := capturePlatformStore(local(fresh), rec, zerolog.Nop())
		ls, ok := got.(*capturestore.LocalStore)
		require.True(t, ok, "%T", got)
		require.Equal(t, capturestore.BackendLocal, rec.recorded)
		require.NoError(t, ls.Close())
	}
}

// Two starts racing with different backends: exactly one is admitted.
func TestBackendAdmittedConcurrentStarts(t *testing.T) {
	for i := 0; i < 50; i++ {
		rec := &fakeRecord{}
		var wg sync.WaitGroup
		var admitted [2]bool
		for j, b := range []string{capturestore.BackendS3, capturestore.BackendLocal} {
			wg.Add(1)
			go func(j int, b string) {
				defer wg.Done()
				admitted[j] = backendAdmitted(rec, b, zerolog.Nop())
			}(j, b)
		}
		wg.Wait()
		require.True(t, admitted[0] != admitted[1], "exactly one start may get a store: %v", admitted)
		require.Equal(t, 2, rec.claims)
	}
}

// A failed local start claims nothing, so a later S3 start is admitted
// without manual repair.
func TestFailedLocalStartLeavesNoClaim(t *testing.T) {
	rec := &fakeRecord{}
	// An invalid prefix fails NewLocal on every platform (off Linux NewLocal
	// refuses anyway); either way the store never initializes.
	bad := &config.Config{CaptureLocalStoragePath: filepath.Join(t.TempDir(), "root"), CaptureS3KeyPrefix: ".staging"}
	require.Nil(t, capturePlatformStore(bad, rec, zerolog.Nop()))
	require.Empty(t, rec.recorded, "a failed local start must not claim the backend")
	require.Zero(t, rec.claims)

	s3 := &config.Config{CaptureS3KeyPrefix: "captures", ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak", ArchiveS3SecretAccessKey: "sk"}
	_, ok := capturePlatformStore(s3, rec, zerolog.Nop()).(*capturestore.Store)
	require.True(t, ok)
	require.Equal(t, capturestore.BackendS3, rec.recorded)
}

// raceRecord reports no owner on the read-only check, but another start wins
// the claim with S3 in between.
type raceRecord struct{ fakeRecord }

func (r *raceRecord) PlatformBackend(context.Context) (string, error) { return "", nil }

// If another start claims S3 between the check and the claim, the local store
// that was initialized is closed and not exposed.
func TestLocalStartLosingTheClaimIsClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the local store starts on Linux only")
	}
	dir := t.TempDir()
	rec := &raceRecord{fakeRecord{recorded: capturestore.BackendS3}}
	require.Nil(t, capturePlatformStore(&config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures"}, rec, zerolog.Nop()))
	// The store was closed: its ownership lock is free again.
	s, err := capturestore.NewLocal(dir, "captures")
	require.NoError(t, err)
	require.NoError(t, s.Close())
}
