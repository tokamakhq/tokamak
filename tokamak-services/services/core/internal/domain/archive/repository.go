package archive

import "context"

// Repository defines the interface for archive metadata persistence.
type Repository interface {
	Create(ctx context.Context, record *ArchiveRecord) error
	GetByRequestID(ctx context.Context, requestID string) (*ArchiveRecord, error)
	List(ctx context.Context, filter ArchiveFilter) ([]ArchiveRecord, int64, error)
}
