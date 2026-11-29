package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Uploader is Stage 2: it claims staged rows, writes the object and any prompt
// blocks the destination does not have yet, then writes the index row and
// deletes the outbox row in one transaction. PutObject is keyed by execution
// id, so a crash between the put and the commit re-puts the same bytes.
type Uploader struct {
	svc      *Service
	log      zerolog.Logger
	breakers sync.Map // destination key → *breaker
	stop     chan struct{}
	done     chan struct{}
}

// NewUploader builds Stage 2 for a service.
func NewUploader(svc *Service, log zerolog.Logger) *Uploader {
	return &Uploader{svc: svc, log: log.With().Str("component", "capture-uploader").Logger(),
		stop: make(chan struct{}), done: make(chan struct{})}
}

// Start runs the upload loop.
func (u *Uploader) Start() {
	if !u.svc.Available() {
		close(u.done)
		return
	}
	go u.run()
	u.log.Info().Int("workers", u.svc.cfg.UploadWorkers).Msg("capture uploader started")
}

// Stop ends the loop after the in-flight pass.
func (u *Uploader) Stop() {
	select {
	case <-u.done:
		return
	default:
	}
	close(u.stop)
	<-u.done
}

func (u *Uploader) run() {
	defer close(u.done)
	t := time.NewTicker(u.svc.cfg.UploadInterval)
	defer t.Stop()
	for {
		for {
			n := u.Pass(context.Background())
			if n == 0 {
				break
			}
			select {
			case <-u.stop:
				return
			default:
			}
		}
		select {
		case <-t.C:
		case <-u.stop:
			return
		}
	}
}

// claimLease is how long a claimed row is invisible to other uploaders.
const claimLease = 2 * time.Minute

// Pass claims and uploads one batch; it returns how many rows it claimed.
func (u *Uploader) Pass(ctx context.Context) int {
	repo := u.svc.repo
	rows, err := repo.ClaimOutbox(ctx, u.svc.cfg.UploadWorkers*8, claimLease)
	if err != nil {
		u.log.Warn().Err(err).Msg("capture outbox claim failed")
		return 0
	}
	if len(rows) == 0 {
		return 0
	}
	sem := make(chan struct{}, u.svc.cfg.UploadWorkers)
	var wg sync.WaitGroup
	for _, row := range rows {
		row := row
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			u.uploadOne(ctx, row)
		}()
	}
	wg.Wait()
	return len(rows)
}

func (u *Uploader) uploadOne(ctx context.Context, row OutboxRow) {
	destKey := fmt.Sprintf("%s:%d", row.Destination, row.OrganizationID)
	if row.Destination == DestinationPlatform {
		destKey = DestinationPlatform
	}
	br := u.breaker(destKey)
	if !br.allow() {
		u.fail(ctx, row, errors.New("destination circuit open after repeated failures"), false)
		return
	}
	err := u.deliver(ctx, row)
	br.record(err == nil)
	if err != nil {
		u.fail(ctx, row, err, true)
		return
	}
	u.svc.metrics.Uploaded.Add(1)
}

func (u *Uploader) deliver(ctx context.Context, row OutboxRow) error {
	store, err := u.svc.StoreFor(ctx, row.OrganizationID, row.Destination)
	if err != nil {
		return err
	}
	var sc Sidecar
	if len(row.Sidecar) > 0 {
		raw, err := Gunzip(row.Sidecar)
		if err != nil {
			return fmt.Errorf("sidecar: %w", err)
		}
		if err := json.Unmarshal(raw, &sc); err != nil {
			return fmt.Errorf("sidecar: %w", err)
		}
	}
	shas := make([]string, 0, len(sc.Blocks)+len(sc.Blobs))
	for h := range sc.Blocks {
		shas = append(shas, h)
	}
	for h := range sc.Blobs {
		shas = append(shas, h)
	}
	known, err := u.svc.repo.KnownBlocks(ctx, row.OrganizationID, row.Destination, shas)
	if err != nil {
		return err
	}
	sizes := map[string]int{}
	putCtx := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, 15*time.Second) }
	for h, b := range sc.Blocks {
		sizes[h] = len(b)
		if known[h] {
			continue
		}
		gz, err := gzipJSON(json.RawMessage(b))
		if err != nil {
			return err
		}
		c, cancel := putCtx()
		err = store.Put(c, BlockKey(store.Prefix(), row.OrganizationID, h), gz, "application/gzip", "")
		cancel()
		if err != nil {
			return fmt.Errorf("put block: %w", err)
		}
	}
	for h, b := range sc.Blobs {
		if known[h] {
			sizes[h] = len(b.Data)
			continue
		}
		data, err := decodeB64(b.Data)
		if err != nil {
			return err
		}
		sizes[h] = len(data)
		c, cancel := putCtx()
		err = store.Put(c, BlobKey(store.Prefix(), row.OrganizationID, h), data, b.MediaType, "")
		cancel()
		if err != nil {
			return fmt.Errorf("put blob: %w", err)
		}
	}
	c, cancel := putCtx()
	// Stored gzipped, but never with Content-Encoding: gzip. A proxy in front
	// of the bucket (Cloudflare in front of an S3-compatible origin) would
	// decode such an object for a reader that does not accept gzip, and the
	// AWS SDK declares exactly that on GetObject; the record would come back
	// as plain JSON under a .json.gz key. application/gzip and the .gz suffix
	// describe the object; Gunzip tolerates either form for objects written
	// before this rule.
	err = store.Put(c, row.ObjectKey, row.Payload, "application/gzip", "")
	cancel()
	if err != nil {
		return fmt.Errorf("put record: %w", err)
	}
	row.Index.Bucket = store.Bucket()
	return u.svc.repo.CompleteOutbox(ctx, row, shas, sizes)
}

func (u *Uploader) fail(ctx context.Context, row OutboxRow, cause error, countAttempt bool) {
	attempts := row.Attempts
	if countAttempt {
		attempts++
		u.svc.metrics.UploadFailures.Add(1)
	}
	dead := attempts >= u.svc.cfg.MaxAttempts
	backoff := time.Duration(1<<min(attempts, 11)) * time.Second // 2 s … ~34 min
	if !countAttempt {
		backoff = breakerOpenFor
	}
	if dead {
		u.svc.metrics.DeadLettered.Add(1)
		u.log.Warn().Err(cause).Str("execution_id", row.ExecutionID).Uint("org", row.OrganizationID).Msg("capture record dead-lettered")
	}
	// last_error is shown to the organization (last_dead_letter_error), so it
	// carries a stable code, never the raw error text, which can quote hosts
	// or response bodies. The cause itself stays in the logs.
	u.log.Debug().Err(cause).Str("execution_id", row.ExecutionID).Uint("org", row.OrganizationID).Msg("capture upload failed")
	msg := "upload failed (" + ProbeErrorCode(cause) + ")"
	if err := u.svc.repo.FailOutbox(ctx, row.ID, attempts, time.Now().Add(backoff), msg, dead); err != nil {
		u.log.Warn().Err(err).Msg("capture outbox failure not recorded")
	}
}

// ── per-destination circuit breaker ─────────────────────────────────────────

const (
	breakerThreshold = 5
	breakerOpenFor   = 60 * time.Second
)

type breaker struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

func (u *Uploader) breaker(key string) *breaker {
	b, _ := u.breakers.LoadOrStore(key, &breaker{})
	return b.(*breaker)
}

func (b *breaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Now().After(b.openUntil)
}

func (b *breaker) record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.failures = 0
		return
	}
	b.failures++
	if b.failures >= breakerThreshold {
		b.openUntil = time.Now().Add(breakerOpenFor)
		b.failures = 0
	}
}
