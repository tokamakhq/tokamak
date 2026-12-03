package capturestore

import "tokamak/core/internal/domain/capture"

// The two platform backends, as capture_platform_backend records them.
const (
	BackendS3    = "s3"
	BackendLocal = "local"
)

// BackendOf is the platform backend kind of a platform store.
func BackendOf(s capture.ObjectStore) string {
	if _, ok := s.(*LocalStore); ok {
		return BackendLocal
	}
	return BackendS3
}
