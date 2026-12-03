package capture

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound is returned for a missing settings, destination or record.
var ErrNotFound = errors.New("capture: not found")

// OutboxRow is one staged record claimed by the uploader.
type OutboxRow struct {
	ID             int64
	ExecutionID    string
	OrganizationID uint
	Destination    string
	ObjectKey      string
	Payload        []byte
	Sidecar        []byte
	Index          IndexRow
	Attempts       int
}

// Stats are an organization's capture counters.
type Stats struct {
	Records24h      int64      `json:"records_24h"`
	Records7d       int64      `json:"records_7d"`
	StoredBytes7d   int64      `json:"stored_bytes_7d"`
	Staged          int64      `json:"staged"`
	OldestStagedSec int64      `json:"oldest_staged_seconds"`
	DeadLetters     int64      `json:"dead_letters"`
	LastDeadError   *string    `json:"last_dead_letter_error,omitempty"`
	Dropped         int64      `json:"dropped"`
	LastUploadAt    *time.Time `json:"last_upload_at,omitempty"`
	TotalRecords    int64      `json:"total_records"`
}

// Repository is the capture store (infra/database/repository/capturerepo).
type Repository interface {
	GetSettings(ctx context.Context, orgID uint) (Settings, error)
	UpsertSettings(ctx context.Context, s Settings) (Settings, error)
	AddDropped(ctx context.Context, counts map[uint]int64) error

	GetDestination(ctx context.Context, orgID uint) (Destination, error)
	UpsertDestination(ctx context.Context, d Destination) error
	DeleteDestination(ctx context.Context, orgID uint) error
	MarkDestinationVerified(ctx context.Context, orgID uint, verifiedAt time.Time, lastError *string) error

	InsertOutbox(ctx context.Context, rows []Built) error
	// ClaimOutbox leases up to limit due rows (FOR UPDATE SKIP LOCKED) by
	// pushing next_attempt_at past lease, so concurrent uploaders take
	// disjoint rows.
	ClaimOutbox(ctx context.Context, limit int, lease time.Duration) ([]OutboxRow, error)
	// CompleteOutbox writes the index row, records the blocks now present and
	// deletes the outbox row, in one transaction.
	CompleteOutbox(ctx context.Context, row OutboxRow, blockSHAs []string, blockBytes map[string]int) error
	FailOutbox(ctx context.Context, id int64, attempts int, nextAttempt time.Time, lastError string, deadLetter bool) error
	RetryDeadLetters(ctx context.Context, orgID uint) (int64, error)
	OutboxBytes(ctx context.Context) (int64, error)

	// KnownBlocks returns which of shas the organization's destination already has.
	KnownBlocks(ctx context.Context, orgID uint, provider string, shas []string) (map[string]bool, error)

	Stats(ctx context.Context, orgID uint) (Stats, error)

	// Expired returns records past expires_at after the cursor, ordered by
	// (expires_at, execution_id). It deletes nothing: DeleteRecords removes
	// the index rows whose objects are gone.
	Expired(ctx context.Context, now time.Time, after RecordCursor, limit int) ([]IndexRow, error)
	DeleteRecords(ctx context.Context, executionIDs []string) error
	// StaleBlocks returns blocks whose last_seen is older than their
	// organization's retention, after the given block in key order;
	// DeleteBlocks removes them.
	StaleBlocks(ctx context.Context, now time.Time, after StaleBlock, limit int) ([]StaleBlock, error)
	DeleteBlocks(ctx context.Context, blocks []StaleBlock) error
	// RecordsInRange returns (without deleting) one org's records created in
	// [from, to) after the cursor, ordered by (created_at, execution_id). A
	// non-empty userID narrows it to that principal's records (one person, or
	// one agent's backing principal).
	RecordsInRange(ctx context.Context, orgID uint, userID string, from, to time.Time, after RecordCursor, limit int) ([]IndexRow, error)
}

// RecordCursor is a keyset position over capture_records: At is expires_at
// (Expired) or created_at (RecordsInRange). The zero value starts at the
// beginning.
type RecordCursor struct {
	At time.Time
	ID string
}

// StaleBlock is a block retention will delete.
type StaleBlock struct {
	OrganizationID  uint
	StorageProvider string
	SHA256          string
}

// ObjectStore is one bucket (+ key prefix). Delete of an absent key returns
// nil or an error wrapping ErrNotFound.
type ObjectStore interface {
	Put(ctx context.Context, key string, body []byte, contentType, contentEncoding string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
	Presign(ctx context.Context, key string, ttl time.Duration) (string, error)
	Bucket() string
	Prefix() string
}

// ObjectOpener is an ObjectStore that can stream an object instead of
// buffering it whole (Get). The served download routes use it when the store
// implements it. size is the object's length, or -1 when unknown; the caller
// closes the reader.
type ObjectOpener interface {
	Open(ctx context.Context, key string) (body io.ReadCloser, size int64, err error)
}

// StoreFactory builds object stores: the platform bucket, and a bucket from
// an organization's (decrypted) destination.
type StoreFactory interface {
	Platform() ObjectStore
	ForDestination(ctx context.Context, d Destination) (ObjectStore, error)
}

// Cipher is the at-rest cipher (infra/claudepool.Cipher satisfies it).
type Cipher interface {
	Encrypt(plaintext, aad string) (ciphertext, keyID string, err error)
	Decrypt(keyID, ciphertext, aad string) (string, error)
}

// FeatureChecker answers whether an organization has a feature on
// (organization.Service satisfies it).
type FeatureChecker interface {
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
}

// FeatureKey is the organization feature that switches capture on.
const FeatureKey = "data_capture"
