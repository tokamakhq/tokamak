package infrastructure

import (
	"strings"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/capturestore"
	claudepoolinfra "tokamak/core/internal/infra/claudepool"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/capturerepo"
)

// ProvideCaptureService builds data capture (domain/capture): a DEDICATED
// small connection pool — on CAPTURE_DB_DSN when set, on the core DSN
// otherwise — so capture can never take a connection from settlement or the
// usage writer; the platform bucket from ARCHIVE_S3_* (or, when no bucket is
// set, the CAPTURE_LOCAL_STORAGE_PATH directory) under CAPTURE_S3_KEY_PREFIX; and the Claude Pool cipher for organization bucket
// secrets (nil when no key is configured, which refuses destination writes).
// Never nil: a deployment without a pool or bucket gets a service whose
// Available() is false or whose platform destination is absent.
func ProvideCaptureService(cfg *config.Config, coreDB *gorm.DB, orgs *organization.Service, log zerolog.Logger) *capture.Service {
	l := log.With().Str("component", "capture").Logger()
	ccfg := capture.Config{
		Enabled: cfg.CaptureEnabled, QueueSize: cfg.CaptureQueueSize, BatchRows: cfg.CaptureBatchRows,
		FlushInterval: cfg.CaptureFlushInterval, MaxResponseBytes: cfg.CaptureMaxResponseBytes,
		MemoryBudgetBytes: cfg.CaptureMemoryBudgetBytes, OutboxMaxBytes: cfg.CaptureOutboxMaxBytes,
		PolicyTTL: cfg.CapturePolicyTTL, UploadWorkers: cfg.CaptureUploadWorkers, UploadInterval: cfg.CaptureUploadInterval,
		MaxAttempts: cfg.CaptureMaxAttempts, PlatformQuotaBytes: cfg.CapturePlatformQuota,
		AllowPrivateEndpoints: cfg.CaptureDestinationAllowPrivateEndpoints,
	}
	if cfg.CaptureDestinationAllowPrivateEndpoints {
		l.Warn().Msg("CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS is on: organization buckets may reach http and private addresses (local development only)")
	}
	if !cfg.CaptureEnabled {
		return capture.NewService(ccfg, nil, orgs, nil, nil, l)
	}
	db := coreDB
	dsn := cfg.CaptureDBDSN
	if dsn == "" {
		dsn = cfg.GetDatabaseWriteDSN()
	}
	if bound, err := dbutil.WithSearchPath(dsn, cfg.DBSchema); err == nil {
		if pool, err := database.Connect(database.Config{DatabaseURL: bound, MaxIdle: 2, MaxOpen: max(cfg.CaptureDBMaxOpen, 1),
			MaxLifetime: 30 * time.Minute, LogLevel: gormlogger.Silent}); err == nil {
			db = pool
		} else {
			l.Warn().Err(err).Msg("capture pool could not be opened; using the core pool")
		}
	}
	platform := capturePlatformStore(cfg, l)
	var cipher capture.Cipher
	if cfg.ClaudePoolTokenEncryptionKey != "" {
		c, err := claudepoolinfra.NewCipher(claudepoolinfra.KeyConfig{
			Current: cfg.ClaudePoolTokenEncryptionKey, CurrentID: cfg.ClaudePoolTokenEncryptionKeyID,
			Previous: cfg.ClaudePoolTokenEncryptionKeyPrevious, PreviousID: cfg.ClaudePoolTokenEncryptionKeyIDPrevious,
		})
		if err != nil {
			l.Error().Err(err).Msg("capture destination cipher is misconfigured; organization buckets cannot be stored")
		} else {
			cipher = c
		}
	}
	return capture.NewService(ccfg, capturerepo.New(db), orgs, capturestore.NewFactory(platform, cfg.CaptureDestinationAllowPrivateEndpoints), cipher, l)
}

// capturePlatformStore picks the platform store: the ARCHIVE_S3_* bucket when
// ARCHIVE_S3_BUCKET is set, else CAPTURE_LOCAL_STORAGE_PATH (single-host
// Lite), else none. A set bucket is the operator's choice of S3: when its
// configuration is incomplete or invalid there is NO platform store (an
// error is logged), never a silent fall back to local disk.
func capturePlatformStore(cfg *config.Config, l zerolog.Logger) capture.ObjectStore {
	if strings.TrimSpace(cfg.ArchiveS3Bucket) != "" {
		if cfg.CaptureLocalStoragePath != "" {
			l.Warn().Msg("CAPTURE_LOCAL_STORAGE_PATH is ignored: the ARCHIVE_S3_* platform bucket is configured and takes precedence")
		}
		s, err := capturestore.New(capturestore.Config{Endpoint: cfg.ArchiveS3Endpoint, Region: cfg.ArchiveS3Region,
			Bucket: cfg.ArchiveS3Bucket, Prefix: cfg.CaptureS3KeyPrefix, AccessKeyID: cfg.ArchiveS3AccessKeyID,
			SecretKey: cfg.ArchiveS3SecretAccessKey, UsePathStyle: cfg.ArchiveS3UsePathStyle})
		if err != nil {
			l.Error().Err(err).Msg("capture platform bucket (ARCHIVE_S3_*) is misconfigured; no platform store, only organization buckets can be used")
			return nil
		}
		return s
	}
	if cfg.CaptureLocalStoragePath != "" {
		s, err := capturestore.NewLocal(cfg.CaptureLocalStoragePath, cfg.CaptureS3KeyPrefix)
		if err != nil {
			l.Error().Err(err).Msg("capture local storage unusable; only organization buckets can be used")
			return nil
		}
		l.Info().Str("path", s.Root()).Msg("capture platform store is local disk (CAPTURE_LOCAL_STORAGE_PATH; single host, no presigned links)")
		return s
	}
	l.Info().Msg("no platform capture store (ARCHIVE_S3_BUCKET and CAPTURE_LOCAL_STORAGE_PATH unset); organizations need their own destination")
	return nil
}

// ProvideCaptureUploader is Stage 2 of the capture pipeline.
func ProvideCaptureUploader(svc *capture.Service, log zerolog.Logger) *capture.Uploader {
	return capture.NewUploader(svc, log)
}

// ProvideCaptureRetention sweeps expired capture records, objects and blocks.
func ProvideCaptureRetention(svc *capture.Service, cfg *config.Config, log zerolog.Logger) *capture.Retention {
	return capture.NewRetention(svc, cfg.CaptureRetentionInterval, log)
}

// ProvideCaptureManifester folds records into sessions and writes session
// manifests.
func ProvideCaptureManifester(svc *capture.Service, log zerolog.Logger) *capture.Manifester {
	return capture.NewManifester(svc, 2*time.Minute, log)
}

// ProvideCaptureExporter runs queued training-data exports.
func ProvideCaptureExporter(svc *capture.Service, log zerolog.Logger) *capture.Exporter {
	return capture.NewExporter(svc, 5*time.Second, log)
}
