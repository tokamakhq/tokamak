package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/gabriel-vasile/mimetype"
	"github.com/rs/zerolog"

	"tokamak/contract/utils/mediaid"
	"tokamak/contract/utils/platformerrors"
)

// MediaConfig holds media-specific configuration extracted from the main config.
type MediaConfig struct {
	MaxMediaBytes      int64
	RetentionDays      int
	RemoteFetchTimeout time.Duration
	ProxyDownload      bool
	S3URLEnabled       bool
	S3PublicEndpoint   string
	PublicURL          string
}

// minDedupRetention leaves an hour for immediate use and retries without
// extending an existing object's lifetime. Older copies get a fresh upload.
const minDedupRetention = time.Hour

// Repository defines persistence operations needed by the service.
type Repository interface {
	// FindByHash returns the scoped, unexpired match with the latest retention deadline.
	FindByHash(ctx context.Context, scope Scope, hash string) (*MediaObject, error)
	Create(ctx context.Context, obj *MediaObject) error
	GetByID(ctx context.Context, scope Scope, id string) (*MediaObject, error)
}

type RemoteFetcher interface {
	Fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error)
}

// Storage defines media storage operations.
type Storage interface {
	Upload(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	Download(ctx context.Context, key string) (io.ReadCloser, string, error)
}

// Service orchestrates media ingestion and retrieval.
type Service struct {
	cfg     *MediaConfig
	repo    Repository
	storage Storage
	log     zerolog.Logger
	fetcher RemoteFetcher
}

func NewService(cfg *MediaConfig, repo Repository, storage Storage, fetcher RemoteFetcher, log zerolog.Logger) *Service {
	return &Service{
		cfg:     cfg,
		repo:    repo,
		storage: storage,
		log:     log.With().Str("component", "media-service").Logger(),
		fetcher: fetcher,
	}
}

// Ingest stores media and returns metadata. bool indicates whether content was deduplicated.
func (s *Service) Ingest(ctx context.Context, scope Scope, req IngestRequest) (*MediaObject, bool, error) {
	if !scope.Valid() {
		return nil, false, ingestError(ctx, platformerrors.ErrorTypeForbidden, "validate", "media requires an authenticated owner and organization", nil)
	}
	data, err := s.loadBytes(ctx, req.Source)
	if err != nil {
		return nil, false, err
	}

	if int64(len(data)) == 0 {
		return nil, false, ingestError(ctx, platformerrors.ErrorTypeValidation, "validate", "file is empty", nil)
	}
	if int64(len(data)) > s.cfg.MaxMediaBytes {
		return nil, false, ingestError(ctx, platformerrors.ErrorTypeValidation, "validate", "file exceeds media size limit", nil)
	}

	detected := mimetype.Detect(data)
	mimeType := detected.String()
	ext := strings.TrimPrefix(filepath.Ext(strings.TrimSpace(req.Filename)), ".")
	if ext == "" {
		ext = strings.TrimPrefix(detected.Extension(), ".")
	}
	if ext == "" {
		ext = "bin"
	}

	sum := sha256.Sum256(data)
	hash := fmt.Sprintf("%x", sum[:])

	if existing, err := s.repo.FindByHash(ctx, scope, hash); err != nil {
		return nil, false, ingestError(ctx, platformerrors.ErrorTypeDatabaseError, "lookup", "media lookup failed", err)
	} else if existing != nil && existing.OrganizationID == scope.OrganizationID && existing.OwnerID == scope.OwnerID && existing.RetentionUntil.After(time.Now().Add(minDedupRetention)) {
		return existing, true, nil
	}

	id := mediaid.New()
	key := fmt.Sprintf("files/%s.%s", id, ext)

	if err := s.storage.Upload(ctx, key, bytes.NewReader(data), int64(len(data)), mimeType); err != nil {
		return nil, false, ingestError(ctx, platformerrors.ErrorTypeInternal, "upload", "media storage failed", err)
	}

	obj := &MediaObject{
		OrganizationID:  scope.OrganizationID,
		OwnerID:         scope.OwnerID,
		ID:              id,
		StorageProvider: "s3",
		StorageKey:      key,
		MimeType:        mimeType,
		Bytes:           int64(len(data)),
		Sha256:          hash,
		CreatedBy:       fmt.Sprint(scope.OwnerID),
		RetentionUntil:  time.Now().Add(time.Duration(s.cfg.RetentionDays) * 24 * time.Hour),
	}

	if err := s.repo.Create(ctx, obj); err != nil {
		return nil, false, ingestError(ctx, platformerrors.ErrorTypeDatabaseError, "create", "media persistence failed", err)
	}

	return obj, false, nil
}

// Download fetches object contents for proxying.
func (s *Service) Download(ctx context.Context, scope Scope, id string) (io.ReadCloser, string, error) {
	obj, err := s.Get(ctx, scope, id)
	if err != nil {
		return nil, "", err
	}
	if obj == nil {
		return nil, "", fmt.Errorf("media %s not found", id)
	}
	reader, mime, err := s.storage.Download(ctx, obj.StorageKey)
	if err != nil {
		return nil, "", err
	}
	if mime == "" {
		mime = obj.MimeType
	}
	return reader, mime, nil
}

// Get returns media metadata.
func (s *Service) Get(ctx context.Context, scope Scope, id string) (*MediaObject, error) {
	if !scope.Valid() {
		return nil, errors.New("media requires an authenticated owner and organization")
	}
	obj, err := s.repo.GetByID(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	if obj == nil || obj.OrganizationID != scope.OrganizationID || obj.OwnerID != scope.OwnerID || !obj.RetentionUntil.After(time.Now()) {
		return nil, fmt.Errorf("media %s not found", id)
	}
	return obj, nil
}

func (s *Service) loadBytes(ctx context.Context, source Source) ([]byte, error) {
	switch strings.ToLower(source.Type) {
	case "data_url", "datauri", "dataurl":
		if int64(len(source.DataURL)) > s.cfg.MaxMediaBytes*4/3+4096 {
			return nil, ingestError(ctx, platformerrors.ErrorTypeValidation, "validate", "media data URL exceeds size limit", nil)
		}
		data, err := decodeDataURL(source.DataURL)
		if err != nil {
			return nil, ingestError(ctx, platformerrors.ErrorTypeValidation, "validate", "invalid media data URL", err)
		}
		return data, nil
	case "remote_url", "remoteuri", "remote":
		if s.fetcher == nil {
			return nil, ingestError(ctx, platformerrors.ErrorTypeInternal, "remote_fetch", "remote media fetching is unavailable", nil)
		}
		data, err := s.fetcher.Fetch(ctx, source.URL, s.cfg.MaxMediaBytes)
		if err != nil {
			kind := platformerrors.ErrorTypeInternal
			var fetchErr *platformerrors.PlatformError
			if errors.As(err, &fetchErr) && (fetchErr.Type == platformerrors.ErrorTypeValidation || fetchErr.Type == platformerrors.ErrorTypeExternal) {
				kind = fetchErr.Type
			}
			return nil, ingestError(ctx, kind, "remote_fetch", "remote media fetch failed", err)
		}
		return data, nil
	default:
		return nil, ingestError(ctx, platformerrors.ErrorTypeValidation, "validate", "unknown media source type", nil)
	}
}

func decodeDataURL(value string) ([]byte, error) {
	if value == "" {
		return nil, errors.New("data_url is required")
	}
	parts := strings.SplitN(value, ",", 2)
	if len(parts) != 2 {
		return nil, errors.New("invalid data url")
	}
	if !strings.Contains(parts[0], ";base64") {
		return nil, errors.New("data url must be base64 encoded")
	}
	return base64.StdEncoding.DecodeString(parts[1])
}
