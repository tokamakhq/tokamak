package infrastructure

import (
	"context"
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
	repo := capturerepo.New(db)
	platform := capturePlatformStore(cfg, repo, l)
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
	return capture.NewService(ccfg, repo, orgs, capturestore.NewFactory(platform, cfg.CaptureDestinationAllowPrivateEndpoints), cipher, l)
}

// platformBackendRecord is the durable record of which backend owns the
// platform capture objects (capturerepo.Repository).
type platformBackendRecord interface {
	PlatformBackend(ctx context.Context) (string, error)
	ClaimPlatformBackend(ctx context.Context, configured string) (string, error)
}

// capturePlatformStore picks the platform store: the ARCHIVE_S3_* bucket when
// ARCHIVE_S3_BUCKET is set, else CAPTURE_LOCAL_STORAGE_PATH (single-host
// Lite), else none. A set bucket is the operator's choice of S3: when its
// configuration is incomplete or invalid there is NO platform store (an
// error is logged), never a silent fall back to local disk.
//
// Capture rows record the "platform" provider, not which backend received
// the object; capture_platform_backend (migration 000002) records which
// backend owns the platform objects. Before the store is handed to anything
// (reads, presigns, deletes and writes alike), the owner is claimed
// atomically: recorded if absent ("s3" when platform object references
// already exist, since the platform store was S3-only before Tokamak Lite;
// the configured backend on a fresh install) and read back. When the owner
// is the other backend, no platform store is started: rows fail to resolve
// with a clear "platform capture bucket is not configured" instead of
// reaching a store that never held them, and the error log points to the
// move procedure. Errors fail closed.
//
// Local disk is claimed only once it is usable: an owner already recorded
// for S3 refuses it before anything is created, then NewLocal runs, and
// only after it succeeds is "local" claimed. A failed local start therefore
// leaves no claim behind (a later S3 start is not blocked by it), and if
// another start claimed S3 meanwhile, the local store is closed unused.
func capturePlatformStore(cfg *config.Config, rec platformBackendRecord, l zerolog.Logger) capture.ObjectStore {
	if strings.TrimSpace(cfg.ArchiveS3Bucket) != "" {
		s, err := capturestore.New(capturestore.Config{Endpoint: cfg.ArchiveS3Endpoint, Region: cfg.ArchiveS3Region,
			Bucket: cfg.ArchiveS3Bucket, Prefix: cfg.CaptureS3KeyPrefix, AccessKeyID: cfg.ArchiveS3AccessKeyID,
			SecretKey: cfg.ArchiveS3SecretAccessKey, UsePathStyle: cfg.ArchiveS3UsePathStyle})
		if err != nil {
			l.Error().Err(err).Msg("capture platform bucket (ARCHIVE_S3_*) is misconfigured; no platform store, only organization buckets can be used")
			return nil
		}
		if !backendAdmitted(rec, capturestore.BackendS3, l) {
			return nil
		}
		if cfg.CaptureLocalStoragePath != "" {
			l.Warn().Msg("CAPTURE_LOCAL_STORAGE_PATH is ignored: the ARCHIVE_S3_* platform bucket is configured and takes precedence")
		}
		return s
	}
	if cfg.CaptureLocalStoragePath != "" {
		if !backendNotOwnedElsewhere(rec, capturestore.BackendLocal, l) {
			return nil // checked first: nothing is created on disk
		}
		s, err := capturestore.NewLocal(cfg.CaptureLocalStoragePath, cfg.CaptureS3KeyPrefix)
		if err != nil {
			l.Error().Err(err).Msg("capture local storage unusable; only organization buckets can be used")
			return nil // nothing claimed
		}
		if !backendAdmitted(rec, capturestore.BackendLocal, l) {
			_ = s.Close() // another backend won the claim: never exposed
			return nil
		}
		l.Info().Str("path", s.Root()).Msg("capture platform store is local disk (CAPTURE_LOCAL_STORAGE_PATH; single host, no presigned links)")
		return s
	}
	l.Info().Msg("no platform capture store (ARCHIVE_S3_BUCKET and CAPTURE_LOCAL_STORAGE_PATH unset); organizations need their own destination")
	return nil
}

// backendNotOwnedElsewhere reports whether no other backend is recorded as
// the owner, without recording anything. Any error fails closed. No record
// source (no database) admits it.
func backendNotOwnedElsewhere(rec platformBackendRecord, configured string, l zerolog.Logger) bool {
	if rec == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner, err := rec.PlatformBackend(ctx)
	if err != nil {
		l.Error().Err(err).Msg("capture platform store NOT started: the platform capture backend owner could not be read")
		return false
	}
	if owner != "" && owner != configured {
		logBackendMismatch(l, owner, configured)
		return false
	}
	return true
}

// logBackendMismatch explains a refused platform store and points to the
// move procedure (docs/reference/data-capture.md, "Storage layout").
func logBackendMismatch(l zerolog.Logger, owner, configured string) {
	l.Error().Str("recorded_backend", owner).Str("configured_backend", configured).
		Msg("capture platform store NOT started: the platform capture objects belong to the recorded backend, not the configured one; " +
			"starting it would point existing records, sessions, exports and blocks at a store that never held them. " +
			"To keep serving them, restore the previous configuration. To move them, follow the documented procedure " +
			"(tokamak-services/docs/reference/data-capture.md, Storage layout): stop every core instance and let it drain, " +
			"keep all of them stopped, make the final copy of every platform object to the new backend under the same keys, " +
			"verify the copy (keys and sizes or checksums), then record the new owner with this upsert " +
			"(an inferred S3 owner may have no row yet, so a plain UPDATE could change nothing): " +
			capturerepo.RecordOwnerSQL(configured) + " " +
			"Verify it with SELECT backend FROM capture_platform_backend; (one row, '" + configured + "'), " +
			"change the configuration, and only then start core again. The owner is checked when a store starts, " +
			"so it does not fence a core that is still running")
}

// backendAdmitted claims the platform backend owner atomically and reports
// whether it is the configured backend. Any error fails closed. No record
// source (no database) admits it.
func backendAdmitted(rec platformBackendRecord, configured string, l zerolog.Logger) bool {
	if rec == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner, err := rec.ClaimPlatformBackend(ctx, configured)
	if err != nil {
		l.Error().Err(err).Msg("capture platform store NOT started: the platform capture backend owner could not be recorded or read")
		return false
	}
	if owner != configured {
		logBackendMismatch(l, owner, configured)
		return false
	}
	return true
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
