package archive

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// ServiceConfig holds archive service configuration.
type ServiceConfig struct {
	Enabled     bool
	S3Bucket    string
	KeyPrefix   string
	Compression bool
	BufferSize  int
	Workers     int
}

// Service manages async archival of request/response payloads.
type Service struct {
	repo    Repository
	storage Storage
	cfg     ServiceConfig
	log     zerolog.Logger
	ch      chan *ArchivePayload
	wg      sync.WaitGroup
	stop    chan struct{}
}

// NewService creates a new archive service.
func NewService(repo Repository, storage Storage, cfg ServiceConfig, log zerolog.Logger) *Service {
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = 100
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	return &Service{
		repo:    repo,
		storage: storage,
		cfg:     cfg,
		log:     log.With().Str("component", "archive-service").Logger(),
		ch:      make(chan *ArchivePayload, cfg.BufferSize),
		stop:    make(chan struct{}),
	}
}

// Start launches the worker pool for processing archive payloads.
func (s *Service) Start() {
	if !s.cfg.Enabled {
		s.log.Info().Msg("Archive service disabled")
		return
	}
	for i := 0; i < s.cfg.Workers; i++ {
		s.wg.Add(1)
		go s.worker(i)
	}
	s.log.Info().
		Int("workers", s.cfg.Workers).
		Int("buffer_size", s.cfg.BufferSize).
		Str("bucket", s.cfg.S3Bucket).
		Msg("Archive service started")
}

// Stop gracefully shuts down the worker pool.
func (s *Service) Stop() {
	if !s.cfg.Enabled {
		return
	}
	close(s.stop)
	s.wg.Wait()
	s.log.Info().Msg("Archive service stopped")
}

// Enqueue adds a payload to the archive queue. Never blocks the caller.
func (s *Service) Enqueue(payload *ArchivePayload) {
	if !s.cfg.Enabled || payload == nil {
		return
	}
	select {
	case s.ch <- payload:
	default:
		s.log.Warn().
			Str("request_id", payload.RequestID).
			Msg("Archive buffer full, dropping payload")
	}
}

// IsEnabled returns whether the archive service is enabled.
func (s *Service) IsEnabled() bool {
	return s.cfg.Enabled
}

// List retrieves archive records with filtering.
func (s *Service) List(ctx context.Context, filter ArchiveFilter) ([]ArchiveRecord, int64, error) {
	return s.repo.List(ctx, filter)
}

// GetByRequestID retrieves a single archive record by request ID.
func (s *Service) GetByRequestID(ctx context.Context, requestID string) (*ArchiveRecord, error) {
	return s.repo.GetByRequestID(ctx, requestID)
}

// GeneratePresignedURL creates a time-limited URL for downloading an archive payload from S3.
func (s *Service) GeneratePresignedURL(ctx context.Context, key string) (string, error) {
	return s.storage.GeneratePresignedURL(ctx, key)
}

func (s *Service) worker(id int) {
	defer s.wg.Done()
	for {
		select {
		case payload := <-s.ch:
			s.processPayload(payload)
		case <-s.stop:
			// Drain remaining items.
			for {
				select {
				case payload := <-s.ch:
					s.processPayload(payload)
				default:
					return
				}
			}
		}
	}
}

func (s *Service) processPayload(payload *ArchivePayload) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Serialize payload to JSON.
	raw, err := json.Marshal(payload)
	if err != nil {
		s.log.Error().Err(err).Str("request_id", payload.RequestID).Msg("Failed to marshal archive payload")
		return
	}

	payloadSize := int64(len(raw))
	var body []byte
	contentType := "application/json"

	if s.cfg.Compression {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		if _, err := gz.Write(raw); err != nil {
			s.log.Error().Err(err).Str("request_id", payload.RequestID).Msg("Failed to compress payload")
			return
		}
		if err := gz.Close(); err != nil {
			s.log.Error().Err(err).Str("request_id", payload.RequestID).Msg("Failed to finalize gzip")
			return
		}
		body = buf.Bytes()
		contentType = "application/gzip"
	} else {
		body = raw
	}

	compressedSize := int64(len(body))

	// Build S3 key.
	t := payload.Timestamp
	key := fmt.Sprintf("%s/%d/%02d/%02d/%s/%s.json",
		s.cfg.KeyPrefix,
		t.Year(), t.Month(), t.Day(),
		payload.UserID,
		payload.RequestID,
	)
	if s.cfg.Compression {
		key += ".gz"
	}

	// Upload to S3 with retries.
	var uploadErr error
	for attempt := 0; attempt < 3; attempt++ {
		uploadErr = s.storage.Upload(ctx, key, bytes.NewReader(body), compressedSize, contentType)
		if uploadErr == nil {
			break
		}
		s.log.Warn().
			Err(uploadErr).
			Int("attempt", attempt+1).
			Str("request_id", payload.RequestID).
			Msg("S3 upload failed, retrying")
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	if uploadErr != nil {
		s.log.Error().Err(uploadErr).Str("request_id", payload.RequestID).Msg("Failed to upload archive to S3 after retries")
		return
	}

	// Persist metadata to PostgreSQL.
	record := &ArchiveRecord{
		RequestID:           payload.RequestID,
		UserID:              payload.UserID,
		ChatProjectID:       payload.ProjectID,
		Model:               payload.Model,
		Provider:            payload.Provider,
		PromptTokens:        payload.Usage.PromptTokens,
		CompletionTokens:    payload.Usage.CompletionTokens,
		TotalTokens:         payload.Usage.TotalTokens,
		RequestType:         payload.Metadata.RequestType,
		S3Bucket:            s.cfg.S3Bucket,
		S3Key:               key,
		PayloadSizeBytes:    payloadSize,
		CompressedSizeBytes: compressedSize,
		ArchivedAt:          time.Now(),
		CreatedAt:           payload.Timestamp,
	}
	if record.RequestType == "" {
		record.RequestType = "chat"
	}

	if err := s.repo.Create(ctx, record); err != nil {
		s.log.Error().Err(err).Str("request_id", payload.RequestID).Msg("Failed to save archive metadata")
		return
	}

	s.log.Debug().
		Str("request_id", payload.RequestID).
		Str("s3_key", key).
		Int64("payload_size", payloadSize).
		Int64("compressed_size", compressedSize).
		Msg("Payload archived successfully")
}
