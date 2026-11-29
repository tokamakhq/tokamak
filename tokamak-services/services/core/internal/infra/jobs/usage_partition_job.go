package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usageretention"
)

// UsagePartitionJob maintains monthly raw-usage partitions. Automatic deletion
// is blocked until archival can preserve report and settlement evidence.
type UsagePartitionJob struct {
	db            *gorm.DB
	schema        string
	retentionDays int
	interval      time.Duration
	log           zerolog.Logger
	stop          chan struct{}
}

// NewUsagePartitionJob constructs the maintainer: daily sweep, one month of
// partitions created ahead. retentionDays <= 0 disables drops entirely.
func NewUsagePartitionJob(db *gorm.DB, schema string, retentionDays int, log zerolog.Logger) *UsagePartitionJob {
	return &UsagePartitionJob{
		db:            db,
		schema:        schema,
		retentionDays: retentionDays,
		interval:      24 * time.Hour,
		log:           log.With().Str("component", "usage-partition-job").Logger(),
		stop:          make(chan struct{}),
	}
}

// Start kicks off the maintenance loop in a background goroutine.
func (j *UsagePartitionJob) Start() {
	go j.run()
	j.log.Info().
		Dur("interval", j.interval).
		Int("retention_days", j.retentionDays).
		Msg("usage partition job started")
}

// Stop signals the loop to exit.
func (j *UsagePartitionJob) Stop() {
	close(j.stop)
	j.log.Info().Msg("usage partition job stopped")
}

func (j *UsagePartitionJob) run() {
	// Run once at startup so a long-stopped server catches up immediately.
	j.sweep()

	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			j.sweep()
		case <-j.stop:
			return
		}
	}
}

// partitionAdvisoryLock is the cluster-wide key this sweep serializes on.
// Any stable arbitrary int64 works; it only has to differ from other
// advisory-lock users in this database.
const partitionAdvisoryLock int64 = 7101071

func (j *UsagePartitionJob) sweep() {
	if j.db == nil {
		return
	}

	j.pruneClientTelemetry()

	// Each half gets its own budget. Sharing one deadline let a long
	// retention backlog be cut off mid-loop by a timeout that the partition
	// creation had already spent most of.
	if ok := j.withLock(2*time.Minute, func(ctx context.Context) {
		if !j.isPartitioned(ctx) {
			// the schema skipped the conversion on a large table, and the
			// maintenance window has not run yet. Nothing to maintain, and
			// nothing is wrong — say so once per sweep at debug level rather
			// than warning about every failed CREATE ... PARTITION OF.
			j.log.Debug().Msg("token_usage is not partitioned; partition maintenance idle")
			return
		}
		j.ensureUpcoming(ctx)
	}); !ok {
		return
	}

	if j.retentionDays <= 0 {
		return
	}
	j.withLock(5*time.Minute, func(ctx context.Context) {
		if !j.isPartitioned(ctx) {
			return
		}
		j.applyRetention(ctx)
	})
}

// withLock runs fn while holding the cluster-wide partition-maintenance
// advisory lock, so horizontally scaled core replicas do not race each
// other. Concurrent CREATE TABLE IF NOT EXISTS ... PARTITION OF for the
// same month can still raise duplicate_table in Postgres, and a lost race
// would otherwise wait a whole day for the next sweep. Returns false when
// the lock was not acquired (another replica is sweeping) or on error.
func (j *UsagePartitionJob) withLock(budget time.Duration, fn func(context.Context)) bool {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	acquired := false
	// Advisory locks are SESSION scoped, and gorm hands out a different
	// pooled connection per call — so lock and unlock must be pinned to one
	// physical session with Connection(). Without that pin the unlock can
	// land on a different session, return false, and leave the real holder
	// holding the lock until its connection is recycled; every later sweep
	// on every replica would then see "someone else is sweeping" and skip
	// forever, which is the opposite of what this lock is for.
	err := j.db.WithContext(ctx).Connection(func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT pg_try_advisory_lock(?)`, partitionAdvisoryLock).
			Scan(&acquired).Error; err != nil {
			return err
		}
		if !acquired {
			return nil
		}
		defer func() {
			if err := tx.Exec(`SELECT pg_advisory_unlock(?)`, partitionAdvisoryLock).Error; err != nil {
				j.log.Warn().Err(err).Msg("usage partition advisory unlock failed")
			}
		}()

		fn(ctx)
		return nil
	})
	if err != nil {
		j.log.Warn().Err(err).Msg("usage partition advisory lock failed")
		return false
	}
	if !acquired {
		j.log.Debug().Msg("another replica holds the usage partition lock; skipping this sweep")
		return false
	}
	return true
}

// isPartitioned reports whether token_usage is a partitioned table. It is
// not, on any deployment where the schema declined to rewrite a large table.
func (j *UsagePartitionJob) isPartitioned(ctx context.Context) bool {
	var partitioned bool
	err := j.db.WithContext(ctx).Raw(
		`SELECT EXISTS (
		   SELECT 1
		     FROM pg_partitioned_table pt
		     JOIN pg_class c ON c.oid = pt.partrelid
		     JOIN pg_namespace n ON n.oid = c.relnamespace
		    WHERE n.nspname = ? AND c.relname = 'token_usage')`, j.schema).
		Scan(&partitioned).Error
	if err != nil {
		j.log.Warn().Err(err).Msg("usage partition state probe failed")
		return false
	}
	return partitioned
}

// ensureUpcoming creates empty partitions online for the current and next month.
// Existing partitions require no table lock. A busy/populated DEFAULT is left
// intact for operator maintenance; the daily job never relocates facts.
func (j *UsagePartitionJob) ensureUpcoming(ctx context.Context) {
	for _, month := range usageretention.UpcomingMonths(time.Now(), 1) {
		if err := j.db.WithContext(ctx).Exec(`SELECT "`+j.schema+`".ensure_usage_partition(?)`, month).Error; err != nil {
			j.log.Warn().Err(err).Msg("usage partition creation deferred; facts remain queryable in DEFAULT; populated DEFAULT requires operator relocation")
		}
	}
}

// Automatic deletion is unsafe while request reports and settlement reconciliation
// depend on raw evidence. Keep all attached history until an archive/read-through
// contract is implemented; a retention setting must never silently erase facts.
func (j *UsagePartitionJob) applyRetention(ctx context.Context) {
	if j.retentionDays > 0 {
		j.log.Warn().Int("retention_days", j.retentionDays).Msg("usage_retention_blocked: raw evidence retained; archival is required before deletion")
	}
}

// Supplemental client activity has a fixed 93-day lifetime. Financial usage
// retention remains independent and is never affected by this cleanup.
func (j *UsagePartitionJob) pruneClientTelemetry() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for ctx.Err() == nil {
		result := j.db.WithContext(ctx).Exec(`DELETE FROM client_telemetry_events WHERE id IN
   (SELECT id FROM client_telemetry_events WHERE occurred_at < NOW() - INTERVAL '93 days'
    ORDER BY occurred_at LIMIT 10000 FOR UPDATE SKIP LOCKED)`)
		if result.Error != nil {
			j.log.Warn().Err(result.Error).Msg("client telemetry retention failed")
			return
		}
		if result.RowsAffected < 10000 {
			break
		}
	}
	// The session projection is folded from those events and shares
	// their lifetime: a session whose last report is past the horizon has no
	// events left to explain it.
	if err := j.db.WithContext(ctx).Exec(`DELETE FROM client_sessions WHERE last_seen_at < NOW() - INTERVAL '93 days'`).Error; err != nil {
		j.log.Warn().Err(err).Msg("client session retention failed")
	}
}
