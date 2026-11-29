package usagetracking

import (
	"context"
	"sync"
	"time"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

// WriterConfig sizes the batch writer. Zero values take the defaults.
type WriterConfig struct {
	// BufferSize sizes the legacy in-memory queue when no journal is configured.
	// Production Submit waits for its own durable write; it holds no global
	// writer lock across disk or attribution I/O.
	BufferSize int
	// BatchSize flushes when this many events are pending.
	BatchSize int
	// FlushInterval flushes whatever is pending on this cadence.
	FlushInterval time.Duration
}

// flushTimeout bounds one flush end to end (normalization lookups, the
// batched insert with its retry ladder — 3 attempts over ~1.2s — and the
// reservation finalizations). The writer is a single goroutine: without a
// deadline a hung database wedges it forever, the queue fills, and every
// subsequent event drops silently as queue_full.
const flushTimeout = 15 * time.Second

func (c WriterConfig) withDefaults() WriterConfig {
	if c.BufferSize <= 0 {
		c.BufferSize = 2048
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 200
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 500 * time.Millisecond
	}
	return c
}

// batchWriter turns per-request usage events into batched inserts: one
// multi-row statement per flush (raw rows + both rollups, see
// tokenusagerepo.CreateBatchWithRollups) instead of one INSERT plus two
// trigger upserts per request. It owns everything downstream of Submit:
// normalization, org attribution, retries, reservation finalization, drop
// accounting, and the Prometheus series.
type batchWriter struct {
	svc    *Service
	cfg    WriterConfig
	ch     chan UsageEvent
	wg     sync.WaitGroup
	intake sync.WaitGroup

	mu     sync.Mutex
	closed bool

	// state is owned by the single durable replay goroutine.
	state replayState
	// backlogAt is when the shared journal's backlog gauges were last
	// refreshed (replay goroutine only).
	backlogAt time.Time
}

func newBatchWriter(svc *Service, cfg WriterConfig) *batchWriter {
	cfg = cfg.withDefaults()
	return &batchWriter{
		svc: svc,
		cfg: cfg,
		ch:  make(chan UsageEvent, cfg.BufferSize),
	}
}

func (w *batchWriter) start() {
	w.wg.Add(1)
	if w.svc.journal != nil {
		go w.durableLoop()
	} else {
		go w.loop()
	}
}

// stop closes intake and waits for admitted submissions and the worker.
func (w *batchWriter) stop() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		w.intake.Wait()
		w.wg.Wait()
		return
	}
	w.closed = true
	close(w.ch)
	w.mu.Unlock()
	w.intake.Wait()
	w.wg.Wait()
}

// submit enqueues without blocking. False means the event was dropped
// (queue full or writer stopped) and the caller keeps reservation ownership.
func (w *batchWriter) submit(event UsageEvent) bool {
	if isClientTelemetry(event) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	select {
	case w.ch <- event:
		return true
	default:
		usageEventsDropped.WithLabelValues("queue_full").Inc()
		return false
	}
}

func (w *batchWriter) loop() {
	defer w.wg.Done()
	ticker := time.NewTicker(w.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]UsageEvent, 0, w.cfg.BatchSize)
	for {
		select {
		case event, ok := <-w.ch:
			if !ok {
				if len(batch) > 0 {
					w.flush(batch)
				}
				return
			}
			batch = append(batch, event)
			if len(batch) >= w.cfg.BatchSize {
				w.flush(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			usageWriterQueueDepth.Set(float64(len(w.ch)))
			if len(batch) > 0 {
				w.flush(batch)
				batch = batch[:0]
			}
		}
	}
}

// flush persists one batch and settles its reservations. Reservations are
// finalized with actual amounts whether or not the analytics write survived
// — mirroring the legacy contract where a handler fell back to
// FinalizeActual when Record failed — so quota accounting never depends on
// analytics availability.
func (w *batchWriter) flush(events []UsageEvent) {
	// One deadline for the whole flush: a hung database must fail the batch
	// (counted, logged) instead of wedging the single writer goroutine while
	// the queue fills and drops.
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()

	normalized := make([]UsageEvent, 0, len(events))
	rows := make([]*tokenusage.TokenUsage, 0, len(events))
	// Events that write no row but arrived with a reservation: Submit already
	// returned true for them, so the pipeline owns settling the reservation —
	// skipping them entirely would leak the caller's quota until the window
	// expired.
	skipped := make([]UsageEvent, 0)
	for _, event := range events {
		if isClientTelemetry(event) {
			usageEventsDropped.WithLabelValues("nonbilling_telemetry").Inc()
			w.svc.logger.Warn().Err(ErrClientTelemetryNotUsage).Msg("usage_batch_client_telemetry_rejected")
			continue
		}
		n := event.normalize()
		if !n.RecordTokenUsage {
			if n.UsageLimitReservationGroupID != nil {
				skipped = append(skipped, n)
			}
			continue
		}
		n = w.svc.withOrganization(ctx, n)
		// The execution-id BACKSTOP belongs on this path too, not only on the
		// synchronous Record fallback. This is the path real traffic takes, so a
		// synthesis that only ran on the other one covered the case that does not
		// happen and missed the one that does — and `funnel_conformance_test`'s
		// claim that runtime "covers part of the gap" was true only of Record.
		//
		// Every funnel site inline-mints today, so this is unreachable now; the
		// point of a backstop is the site that forgets tomorrow, which would
		// otherwise write NULL silently (the column's absence has no error).
		n = w.svc.ensureExecutionID(n)
		normalized = append(normalized, n)
		rows = append(rows, buildTokenUsage(n))
	}

	if len(rows) > 0 {
		usageWriterFlushRows.Observe(float64(len(rows)))

		writeErr := w.svc.withRetry(ctx, "token_usage_batch", func() error {
			_, err := w.svc.tokenUsageSvc.RecordUsageBatch(ctx, rows)
			return err
		})
		if writeErr != nil {
			usageEventsDropped.WithLabelValues("write_failed").Add(float64(len(rows)))
			w.svc.logDropped(writeErr, "token_usage_batch", normalized[0])
		} else {
			for i, n := range normalized {
				// The repo row carries the cost RecordUsageBatch may have
				// computed; observe that, not the pre-normalization zero.
				n.CostUSD = rows[i].EstimatedCostUSD
				observeEvent(n)
			}
		}
	}

	if w.svc.usageLimitFinalizer == nil {
		return
	}
	finalize := func(n UsageEvent, amount usagelimits.Amount) {
		groupID := *n.UsageLimitReservationGroupID
		if err := w.svc.withRetry(ctx, "usage_limit_finalize", func() error {
			return w.svc.usageLimitFinalizer.FinalizeReservationGroup(ctx, groupID, amount)
		}); err != nil {
			w.svc.logDropped(err, "usage_limit_finalize", n)
		}
	}
	for i, n := range normalized {
		if n.UsageLimitReservationGroupID == nil {
			continue
		}
		finalize(n, usagelimits.Amount{
			Requests:    1,
			TotalTokens: int64(rows[i].TotalTokens),
			CostUSD:     rows[i].EstimatedCostUSD,
		})
	}
	for _, n := range skipped {
		finalize(n, usagelimits.Amount{
			Requests:    1,
			TotalTokens: int64(n.TotalTokens),
			CostUSD:     n.CostUSD,
		})
	}
}
