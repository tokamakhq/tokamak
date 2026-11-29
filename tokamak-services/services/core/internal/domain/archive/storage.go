package archive

import (
	"context"
	"io"
)

// Storage defines the interface for archive payload storage (S3).
type Storage interface {
	Upload(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	Download(ctx context.Context, key string) (io.ReadCloser, error)
	GeneratePresignedURL(ctx context.Context, key string) (string, error)
}
