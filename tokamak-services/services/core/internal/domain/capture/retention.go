package capture

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
)

// Retention deletes index rows AND their objects past expires_at, and prompt
// blocks no record has touched within the organization's retention. It runs
// on every replica; each batch is small and idempotent. Objects go first: a
// row whose object delete failed stays for the next sweep.
type Retention struct {
	svc      *Service
	interval time.Duration
	log      zerolog.Logger
	stop     chan struct{}
	done     chan struct{}
}

// NewRetention builds the sweep.
func NewRetention(svc *Service, interval time.Duration, log zerolog.Logger) *Retention {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	return &Retention{svc: svc, interval: interval, log: log.With().Str("component", "capture-retention").Logger(),
		stop: make(chan struct{}), done: make(chan struct{})}
}

func (r *Retention) Start() {
	if !r.svc.Available() {
		close(r.done)
		return
	}
	go func() {
		defer close(r.done)
		t := time.NewTicker(r.interval)
		defer t.Stop()
		for {
			r.Sweep(context.Background(), time.Now())
			select {
			case <-t.C:
			case <-r.stop:
				return
			}
		}
	}()
}

func (r *Retention) Stop() {
	select {
	case <-r.done:
		return
	default:
	}
	close(r.stop)
	<-r.done
}

// sweepPages bounds one retention pass per kind. Pages walk a keyset, so a
// row kept after a failed object delete never hides the rows behind it.
const sweepPages = 20

// Sweep runs one retention pass; it returns records and blocks deleted. An
// index row or block row is removed only once its object is gone (deleted,
// or already absent); a failed delete keeps the row so the next pass
// retries it.
func (r *Retention) Sweep(ctx context.Context, now time.Time) (records, blocks int) {
	repo := r.svc.repo
	failedRecords, failedBlocks := 0, 0
	var cursor RecordCursor
	for i := 0; i < sweepPages; i++ {
		rows, err := repo.Expired(ctx, now, cursor, 200)
		if err != nil {
			r.log.Warn().Err(err).Msg("capture retention: listing expired records failed")
			break
		}
		if len(rows) == 0 {
			break
		}
		last := rows[len(rows)-1]
		cursor = RecordCursor{At: last.ExpiresAt, ID: last.ExecutionID}
		gone, failed := r.svc.deleteRecordObjects(ctx, rows)
		failedRecords += failed
		if err := repo.DeleteRecords(ctx, gone); err != nil {
			r.log.Warn().Err(err).Msg("capture retention delete failed")
			break
		}
		records += len(gone)
	}
	var after StaleBlock
	for i := 0; i < sweepPages; i++ {
		stale, err := repo.StaleBlocks(ctx, now, after, 500)
		if err != nil {
			r.log.Warn().Err(err).Msg("capture retention: listing stale blocks failed")
			break
		}
		if len(stale) == 0 {
			break
		}
		after = stale[len(stale)-1]
		gone := make([]StaleBlock, 0, len(stale))
		stores := r.svc.newStoreCache()
		for _, b := range stale {
			err := stores.delete(ctx, b.OrganizationID, b.StorageProvider,
				func(prefix string) string { return BlockKey(prefix, b.OrganizationID, b.SHA256) })
			if err == nil {
				err = stores.delete(ctx, b.OrganizationID, b.StorageProvider,
					func(prefix string) string { return BlobKey(prefix, b.OrganizationID, b.SHA256) })
			}
			if err != nil {
				failedBlocks++
				r.log.Debug().Err(err).Uint("org", b.OrganizationID).Str("sha256", b.SHA256).Msg("capture block delete failed; kept for the next sweep")
				continue
			}
			gone = append(gone, b)
		}
		if err := repo.DeleteBlocks(ctx, gone); err != nil {
			r.log.Warn().Err(err).Msg("capture retention block delete failed")
			break
		}
		blocks += len(gone)
	}
	if failedRecords+failedBlocks > 0 {
		r.svc.metrics.RetentionFailures.Add(int64(failedRecords + failedBlocks))
		r.log.Warn().Int("records_failed", failedRecords).Int("blocks_failed", failedBlocks).
			Msg("capture retention: object deletes failed; rows kept for the next sweep")
	}
	if records+blocks > 0 {
		r.log.Info().Int("records", records).Int("blocks", blocks).Msg("capture retention sweep")
	}
	return records, blocks
}

// storeCache memoises StoreFor within one batch, and gives up on a store
// after maxConsecutiveDeleteFailures failed deletes in a row: an unreachable
// bucket then costs a few timeouts per batch rather than one per row, while a
// single undeletable object does not hold back the rest.
type storeCache struct {
	svc    *Service
	stores map[string]*storeState
}

type storeState struct {
	store ObjectStore
	err   error
	fails int
}

const maxConsecutiveDeleteFailures = 3

func (s *Service) newStoreCache() *storeCache {
	return &storeCache{svc: s, stores: map[string]*storeState{}}
}

func storeKey(orgID uint, provider string) string {
	if provider != DestinationOrg {
		return provider
	}
	return fmt.Sprintf("%s:%d", provider, orgID)
}

func (c *storeCache) get(ctx context.Context, orgID uint, provider string) (*storeState, error) {
	key := storeKey(orgID, provider)
	st, ok := c.stores[key]
	if !ok {
		store, err := c.svc.StoreFor(ctx, orgID, provider)
		st = &storeState{store: store, err: err}
		c.stores[key] = st
	}
	return st, st.err
}

// delete deletes one object through the cached store and tracks the
// store's consecutive failures.
func (c *storeCache) delete(ctx context.Context, orgID uint, provider string, key func(prefix string) string) error {
	st, err := c.get(ctx, orgID, provider)
	if err != nil {
		return err
	}
	if err := deleteObject(ctx, st.store, key(st.store.Prefix())); err != nil {
		if st.fails++; st.fails >= maxConsecutiveDeleteFailures {
			st.err = fmt.Errorf("giving up on this destination for the batch: %w", err)
		}
		return err
	}
	st.fails = 0
	return nil
}

// deleteObject deletes one object; an object that is already absent counts
// as deleted.
func deleteObject(ctx context.Context, store ObjectStore, key string) error {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := store.Delete(dctx, key); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// deleteRecordObjects deletes each row's object and returns the execution
// ids whose object is gone, plus how many could not be deleted.
func (s *Service) deleteRecordObjects(ctx context.Context, rows []IndexRow) (gone []string, failed int) {
	gone = make([]string, 0, len(rows))
	stores := s.newStoreCache()
	for _, row := range rows {
		key := row.ObjectKey
		if err := stores.delete(ctx, row.OrganizationID, row.StorageProvider, func(string) string { return key }); err != nil {
			failed++
			s.log.Debug().Err(err).Uint("org", row.OrganizationID).Str("key", row.ObjectKey).Msg("capture object delete failed; index row kept")
			continue
		}
		gone = append(gone, row.ExecutionID)
	}
	return gone, failed
}

// PurgeIncompleteError reports a purge that removed some records but could
// not delete the objects of others; those index rows are kept, so repeating
// the purge retries exactly them.
type PurgeIncompleteError struct {
	Purged int
	Failed int
}

func (e *PurgeIncompleteError) Error() string {
	return fmt.Sprintf("purge incomplete: %d records deleted, %d kept because their objects could not be deleted", e.Purged, e.Failed)
}

// Purge deletes an organization's records (and objects) in [from, to), only
// userID's when it is set (an agent's backing principal, say). Each
// object is deleted before its index row, and a row whose object could not be
// deleted is kept; any such row makes Purge return *PurgeIncompleteError
// together with the count that was deleted.
func (s *Service) Purge(ctx context.Context, orgID uint, userID string, from, to time.Time) (int, error) {
	total, failed := 0, 0
	var cursor RecordCursor
	for {
		rows, err := s.repo.RecordsInRange(ctx, orgID, userID, from, to, cursor, 200)
		if err != nil {
			return total, err
		}
		if len(rows) == 0 {
			break
		}
		last := rows[len(rows)-1]
		cursor = RecordCursor{At: last.CreatedAt, ID: last.ExecutionID}
		gone, f := s.deleteRecordObjects(ctx, rows)
		failed += f
		if err := s.repo.DeleteRecords(ctx, gone); err != nil {
			return total, err
		}
		total += len(gone)
	}
	if failed > 0 {
		s.metrics.RetentionFailures.Add(int64(failed))
		s.log.Warn().Uint("org", orgID).Str("user", userID).Int("purged", total).Int("failed", failed).Msg("capture purge incomplete; index rows kept")
		return total, &PurgeIncompleteError{Purged: total, Failed: failed}
	}
	return total, nil
}

func decodeB64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
