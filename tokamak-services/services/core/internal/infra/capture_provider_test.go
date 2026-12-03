package infrastructure

import (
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
	got := capturePlatformStore(&config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures"}, zerolog.Nop())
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
		ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak", ArchiveS3SecretAccessKey: "sk"}, zerolog.Nop())
	_, ok := got.(*capturestore.Store)
	require.True(t, ok, "want *Store, got %T", got)

	// A set bucket selects S3 even when incomplete: a missing access key or
	// secret means no platform store, never a fall back to local disk.
	for _, cfg := range []*config.Config{
		{CaptureLocalStoragePath: dir, ArchiveS3Bucket: "b", ArchiveS3SecretAccessKey: "sk"},
		{CaptureLocalStoragePath: dir, ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak"},
		{CaptureLocalStoragePath: dir, ArchiveS3Bucket: "b"},
	} {
		got = capturePlatformStore(cfg, zerolog.Nop())
		require.Nil(t, got, "bucket %q with incomplete credentials must not select local disk", cfg.ArchiveS3Bucket)
		require.Nil(t, capturestore.NewFactory(got, false).Platform())
	}

	// Neither: no platform store (an untyped nil, so Platform() == nil).
	got = capturePlatformStore(&config.Config{}, zerolog.Nop())
	require.Nil(t, got)
	require.Nil(t, capturestore.NewFactory(got, false).Platform())
}
