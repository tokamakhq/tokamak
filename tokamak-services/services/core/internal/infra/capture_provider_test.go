package infrastructure

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/config"
	"tokamak/core/internal/infra/capturestore"
)

func TestCapturePlatformStoreSelection(t *testing.T) {
	dir := t.TempDir()

	// Local path only: the local store is the platform store.
	got := capturePlatformStore(&config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures"}, zerolog.Nop())
	local, ok := got.(*capturestore.LocalStore)
	require.True(t, ok, "want *LocalStore, got %T", got)
	require.Equal(t, "local", local.Bucket())
	require.Equal(t, "captures", local.Prefix())
	require.Same(t, local, capturestore.NewFactory(got, false).Platform())

	// Both set: the S3 bucket keeps precedence.
	got = capturePlatformStore(&config.Config{CaptureLocalStoragePath: dir, CaptureS3KeyPrefix: "captures",
		ArchiveS3Bucket: "b", ArchiveS3AccessKeyID: "ak", ArchiveS3SecretAccessKey: "sk"}, zerolog.Nop())
	_, ok = got.(*capturestore.Store)
	require.True(t, ok, "want *Store, got %T", got)

	// Neither: no platform store (an untyped nil, so Platform() == nil).
	got = capturePlatformStore(&config.Config{}, zerolog.Nop())
	require.Nil(t, got)
	require.Nil(t, capturestore.NewFactory(got, false).Platform())
}
