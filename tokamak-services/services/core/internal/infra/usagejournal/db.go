package usagejournal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/database/transaction"
)

// DB is the shared, database-backed usage journal: every
// core replica writes its intake to usage_journal_entries and every replica
// drains it, so usage a replica accepted survives that replica. It implements
// usagetracking.ClaimJournal; the replay contract is documented there.
//
// Put falls back to the per-replica file journal when the insert fails or
// exceeds PutTimeout, so a database outage degrades durability to the file
// journal instead of refusing intake; Drain moves those entries into the table
// once the database answers. The fallback is best effort: on ephemeral disk it
// survives an outage, not the loss of the pod.
type DB struct {
	db       *gorm.DB
	fallback *Journal
	cfg      DBConfig
	owner    string
	logger   zerolog.Logger
}

// DBConfig tunes the journal. Zero values take the defaults.
type DBConfig struct {
	// PutTimeout bounds the request-path insert before the file fallback.
	PutTimeout time.Duration
	// Lease is how long a claim holds its entries; it must exceed one replay
	// tick (the 15s shared deadline) so a live replica keeps its page.
	Lease time.Duration
	// BackoffBase is the delay after the first failed attempt; each further
	// failure doubles it, up to BackoffMax.
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// MaxAttempts dead-letters an entry after this many failed attempts.
	MaxAttempts int
	// Owner prefixes lease tokens (the pod name), for operators reading the
	// table. A random suffix makes every claim's token unique.
	Owner string
}

const (
	defaultPutTimeout  = 2 * time.Second
	defaultLease       = 60 * time.Second
	defaultBackoffBase = 2 * time.Second
	defaultBackoffMax  = time.Hour
	defaultMaxAttempts = 12
	// maxLastError bounds last_error in bytes (the column's CHECK).
	maxLastError = 1024
)

func (c DBConfig) withDefaults() DBConfig {
	if c.PutTimeout <= 0 {
		c.PutTimeout = defaultPutTimeout
	}
	if c.Lease <= 0 {
		c.Lease = defaultLease
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = defaultBackoffBase
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = defaultBackoffMax
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = defaultMaxAttempts
	}
	if c.Owner == "" {
		c.Owner, _ = os.Hostname()
	}
	c.Owner = strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e {
			return '_'
		}
		return r
	}, c.Owner)
	if len(c.Owner) > 60 {
		c.Owner = c.Owner[:60]
	}
	if c.Owner == "" {
		c.Owner = "core"
	}
	return c
}

// NewDB returns the database journal. fallback may be nil (no file fallback).
func NewDB(db *gorm.DB, fallback *Journal, cfg DBConfig, logger zerolog.Logger) *DB {
	cfg = cfg.withDefaults()
	return &DB{db: db, fallback: fallback, cfg: cfg, owner: cfg.Owner,
		logger: logger.With().Str("component", "usage-journal").Logger()}
}

// Ready verifies the journal table exists and is
// reachable, so db mode never boots into a permanent file fallback.
func (d *DB) Ready(ctx context.Context) error {
	var exists bool
	if err := d.db.WithContext(ctx).Raw(`SELECT to_regclass('usage_journal_entries') IS NOT NULL`).Scan(&exists).Error; err != nil {
		return err
	}
	if !exists {
		return errors.New("usage_journal_entries does not exist: apply the core schema migrations or set USAGE_JOURNAL_MODE=file")
	}
	return nil
}

// entryKey is the event's execution id; an event without one (it writes no
// usage row) gets a fresh key, since nothing else identifies it.
func entryKey(event usagetracking.UsageEvent) uuid.UUID {
	if event.ExecutionID != nil && *event.ExecutionID != uuid.Nil {
		return *event.ExecutionID
	}
	return uuid.New()
}

// fileEntryKey keys a drained file entry: its execution id, otherwise the
// file's own uuid name, so draining the same file twice is one entry.
func fileEntryKey(entry usagetracking.JournalEntry) uuid.UUID {
	if entry.Event.ExecutionID != nil && *entry.Event.ExecutionID != uuid.Nil {
		return *entry.Event.ExecutionID
	}
	if id, err := uuid.Parse(strings.TrimSuffix(entry.ID, ".json")); err == nil {
		return id
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("usage-journal-file:"+entry.ID))
}

const insertEntry = `INSERT INTO usage_journal_entries (entry_key, payload) VALUES (?, ?::jsonb)
 ON CONFLICT (entry_key) DO NOTHING`

// Put makes one event durable: one INSERT bounded by PutTimeout, otherwise the
// file fallback. A redelivered execution id is one entry.
func (d *DB) Put(event usagetracking.UsageEvent) error {
	if usagetracking.IsClientTelemetry(event) {
		return usagetracking.ErrClientTelemetryNotUsage
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.cfg.PutTimeout)
	err = d.db.WithContext(ctx).Exec(insertEntry, entryKey(event), string(body)).Error
	cancel()
	if err == nil {
		usagetracking.ObserveJournalIntake("db")
		return nil
	}
	if d.fallback == nil {
		usagetracking.ObserveJournalIntake("failed")
		return fmt.Errorf("usage journal insert: %w", err)
	}
	if ferr := d.fallback.Put(event); ferr != nil {
		usagetracking.ObserveJournalIntake("failed")
		return errors.Join(fmt.Errorf("usage journal insert: %w", err), fmt.Errorf("usage journal file fallback: %w", ferr))
	}
	usagetracking.ObserveJournalIntake("file_fallback")
	d.logger.Warn().Err(err).Msg("usage_journal_db_intake_failed: event parked in the file fallback")
	return nil
}

type claimedRow struct {
	ID            int64
	Payload       string
	Attempts      int
	Persisted     bool
	NextAttemptAt time.Time
}

// Claim leases up to limit due entries on the database clock. SKIP LOCKED
// keeps concurrent claimers on disjoint rows; an unexpired lease is skipped.
func (d *DB) Claim(ctx context.Context, limit int) (string, []usagetracking.ClaimedEntry, error) {
	if limit <= 0 {
		return "", nil, nil
	}
	lease := d.owner + ":" + uuid.NewString()
	var rows []claimedRow
	err := d.db.WithContext(ctx).Raw(`WITH due AS (
  SELECT id FROM usage_journal_entries
   WHERE dead_lettered_at IS NULL AND next_attempt_at <= clock_timestamp()
     AND (lease_until IS NULL OR lease_until <= clock_timestamp())
   ORDER BY next_attempt_at, id
   LIMIT ? FOR UPDATE SKIP LOCKED)
UPDATE usage_journal_entries e
   SET lease_owner = ?, lease_until = clock_timestamp() + ? * interval '1 microsecond'
  FROM due WHERE e.id = due.id
RETURNING e.id, e.payload::text AS payload, e.attempts, e.persisted_at IS NOT NULL AS persisted, e.next_attempt_at`,
		limit, lease, d.cfg.Lease.Microseconds()).Scan(&rows).Error
	if err != nil {
		return "", nil, err
	}
	sort.Slice(rows, func(i, k int) bool {
		if !rows[i].NextAttemptAt.Equal(rows[k].NextAttemptAt) {
			return rows[i].NextAttemptAt.Before(rows[k].NextAttemptAt)
		}
		return rows[i].ID < rows[k].ID
	})
	out := make([]usagetracking.ClaimedEntry, 0, len(rows))
	var corrupt []string
	for _, row := range rows {
		id := strconv.FormatInt(row.ID, 10)
		var event usagetracking.UsageEvent
		if err := json.Unmarshal([]byte(row.Payload), &event); err != nil {
			corrupt = append(corrupt, id)
			continue
		}
		out = append(out, usagetracking.ClaimedEntry{ID: id, Event: event, Attempts: row.Attempts, Persisted: row.Persisted})
	}
	if len(corrupt) > 0 {
		// Retain undecodable evidence for an operator; never meter or delete it.
		cause := errors.New("usage journal payload does not decode as a usage event")
		if err := d.Fail(ctx, lease, corrupt, cause, true); err != nil {
			d.logger.Error().Err(err).Msg("usage_journal_corrupt_entry_not_dead_lettered")
		}
	}
	return lease, out, nil
}

func parseIDs(ids []string) ([]int64, error) {
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid usage journal id")
		}
		out = append(out, n)
	}
	return out, nil
}

// lockHeld locks the given entries this lease still owns and returns their ids.
func lockHeld(tx *gorm.DB, lease string, ids []int64) (map[int64]bool, error) {
	if err := tx.Exec(`SET LOCAL lock_timeout = '5s'`).Error; err != nil {
		return nil, err
	}
	var held []int64
	if err := tx.Raw(`SELECT id FROM usage_journal_entries WHERE id = ANY(?) AND lease_owner = ? ORDER BY id FOR UPDATE`,
		pq.Array(ids), lease).Scan(&held).Error; err != nil {
		return nil, err
	}
	set := make(map[int64]bool, len(held))
	for _, id := range held {
		set[id] = true
	}
	return set, nil
}

// Persist runs write and the entries' acknowledgement in one transaction; see
// usagetracking.ClaimJournal.
func (d *DB) Persist(ctx context.Context, lease string, entries []usagetracking.ClaimedEntry,
	write func(ctx context.Context, held []usagetracking.ClaimedEntry) ([]usagetracking.ClaimedEntry, error)) error {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	numeric, err := parseIDs(ids)
	if err != nil || len(numeric) == 0 {
		return err
	}
	return d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		heldSet, err := lockHeld(tx, lease, numeric)
		if err != nil || len(heldSet) == 0 {
			return err
		}
		held := make([]usagetracking.ClaimedEntry, 0, len(heldSet))
		for i, e := range entries {
			if heldSet[numeric[i]] {
				held = append(held, e)
			}
		}
		settle, err := write(transaction.WithTx(ctx, tx), held)
		if err != nil {
			return err
		}
		keep := map[string]bool{}
		var keepIDs []int64
		var payloads []string
		for _, e := range settle {
			n, err := strconv.ParseInt(e.ID, 10, 64)
			if err != nil || !heldSet[n] {
				return fmt.Errorf("usage journal persist returned an entry it does not hold")
			}
			body, err := json.Marshal(e.Event)
			if err != nil {
				return err
			}
			keep[e.ID] = true
			keepIDs = append(keepIDs, n)
			payloads = append(payloads, string(body))
		}
		var done []int64
		for _, e := range held {
			if !keep[e.ID] {
				n, _ := strconv.ParseInt(e.ID, 10, 64)
				done = append(done, n)
			}
		}
		if len(done) > 0 {
			if err := tx.Exec(`DELETE FROM usage_journal_entries WHERE id = ANY(?)`, pq.Array(done)).Error; err != nil {
				return err
			}
		}
		if len(keepIDs) > 0 {
			if err := tx.Exec(`UPDATE usage_journal_entries e SET persisted_at = clock_timestamp(), payload = v.payload
  FROM unnest(?::bigint[], ?::jsonb[]) AS v(id, payload) WHERE e.id = v.id`,
				pq.Array(keepIDs), pq.Array(payloads)).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// Settle runs settle and deletes the entry in one transaction.
func (d *DB) Settle(ctx context.Context, lease, id string, settle func(ctx context.Context) error) (bool, error) {
	numeric, err := parseIDs([]string{id})
	if err != nil {
		return false, err
	}
	held := false
	err = d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		heldSet, err := lockHeld(tx, lease, numeric)
		if err != nil || len(heldSet) == 0 {
			return err
		}
		if err := settle(transaction.WithTx(ctx, tx)); err != nil {
			return err
		}
		if err := tx.Exec(`DELETE FROM usage_journal_entries WHERE id = ?`, numeric[0]).Error; err != nil {
			return err
		}
		held = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return held, nil
}

// Fail counts a failed attempt on held entries: exponential backoff on the
// database clock, bounded last error, dead-letter on final or at the cap.
func (d *DB) Fail(ctx context.Context, lease string, ids []string, cause error, final bool) error {
	numeric, err := parseIDs(ids)
	if err != nil || len(numeric) == 0 {
		return err
	}
	return d.db.WithContext(ctx).Exec(`UPDATE usage_journal_entries
   SET attempts = LEAST(attempts + 1, 1000), last_error = ?, lease_owner = NULL, lease_until = NULL,
       next_attempt_at = clock_timestamp()
         + LEAST(? * power(2, LEAST(attempts, 30)), ?) * interval '1 microsecond',
       dead_lettered_at = CASE WHEN ? OR attempts + 1 >= ? THEN clock_timestamp() END
 WHERE id = ANY(?) AND lease_owner = ?`,
		boundError(cause), float64(d.cfg.BackoffBase.Microseconds()), float64(d.cfg.BackoffMax.Microseconds()),
		final, d.cfg.MaxAttempts, pq.Array(numeric), lease).Error
}

// Release returns held entries without counting an attempt.
func (d *DB) Release(ctx context.Context, lease string, ids []string) error {
	numeric, err := parseIDs(ids)
	if err != nil || len(numeric) == 0 {
		return err
	}
	return d.db.WithContext(ctx).Exec(`UPDATE usage_journal_entries SET lease_owner = NULL, lease_until = NULL
 WHERE id = ANY(?) AND lease_owner = ?`, pq.Array(numeric), lease).Error
}

// Drain moves up to limit file-fallback entries into the table, acknowledging
// each file only after its row committed (idempotent on the entry key). OTLP
// events a legacy journal may hold are inserted dead-lettered: retained for an
// operator, never metered.
func (d *DB) Drain(ctx context.Context, limit int) (int, error) {
	if d.fallback == nil || limit <= 0 {
		return 0, nil
	}
	entries, pendingErr := d.fallback.Pending(limit)
	moved := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			return moved, ctx.Err()
		}
		body, err := json.Marshal(entry.Event)
		if err != nil {
			return moved, err
		}
		key := fileEntryKey(entry)
		if usagetracking.IsClientTelemetry(entry.Event) {
			err = d.db.WithContext(ctx).Exec(`INSERT INTO usage_journal_entries (entry_key, payload, last_error, dead_lettered_at)
 VALUES (?, ?::jsonb, ?, clock_timestamp()) ON CONFLICT (entry_key) DO NOTHING`,
				key, string(body), boundError(usagetracking.ErrClientTelemetryNotUsage)).Error
		} else {
			err = d.db.WithContext(ctx).Exec(insertEntry, key, string(body)).Error
		}
		if isDataError(err) {
			// This entry can never be stored (e.g. a NUL the jsonb type refuses);
			// keep its file for an operator and let the rest of the page drain.
			d.logger.Error().Err(err).Str("journal_id", entry.ID).Msg("usage_journal_fallback_entry_unstorable")
			continue
		}
		if err != nil {
			return moved, err
		}
		if err := d.fallback.Ack(entry.ID); err != nil {
			return moved, err
		}
		moved++
	}
	return moved, pendingErr
}

// DrainAll drains the file fallback until it is empty, ctx ends or a page
// fails. Run once at startup so a replica's leftover file journal (an earlier
// file-mode run or an outage) reaches the shared table.
func (d *DB) DrainAll(ctx context.Context) (int, error) {
	total := 0
	for {
		n, err := d.Drain(ctx, 200)
		total += n
		if err != nil || n == 0 {
			return total, err
		}
	}
}

// Backlog reports pending and dead-lettered counts and the oldest pending
// entry's age on the database clock.
func (d *DB) Backlog(ctx context.Context) (usagetracking.JournalBacklog, error) {
	var row struct {
		Pending       int64
		DeadLettered  int64
		OldestSeconds float64
	}
	err := d.db.WithContext(ctx).Raw(`SELECT
 (SELECT count(*) FROM usage_journal_entries WHERE dead_lettered_at IS NULL) AS pending,
 (SELECT count(*) FROM usage_journal_entries WHERE dead_lettered_at IS NOT NULL) AS dead_lettered,
 COALESCE((SELECT EXTRACT(EPOCH FROM clock_timestamp() - created_at) FROM usage_journal_entries
            WHERE dead_lettered_at IS NULL ORDER BY id LIMIT 1), 0)::float8 AS oldest_seconds`).Scan(&row).Error
	if err != nil {
		return usagetracking.JournalBacklog{}, err
	}
	return usagetracking.JournalBacklog{
		Pending: int(row.Pending), DeadLettered: int(row.DeadLettered),
		OldestAge: time.Duration(row.OldestSeconds * float64(time.Second)),
	}, nil
}

// isDataError reports a PostgreSQL data exception (SQLSTATE class 22): the
// value itself is refused, so retrying it cannot help.
func isDataError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "22")
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return strings.HasPrefix(string(pqErr.Code), "22")
	}
	return false
}

// boundError renders an error for last_error: valid UTF-8, no NUL (text
// rejects it), at most maxLastError bytes cut on a rune boundary.
func boundError(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ReplaceAll(strings.ToValidUTF8(err.Error(), "�"), "\x00", "")
	if len(s) <= maxLastError {
		return s
	}
	cut := maxLastError
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var _ usagetracking.ClaimJournal = (*DB)(nil)
