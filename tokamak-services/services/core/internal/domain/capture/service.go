package capture

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"
)

// Config bounds the pipeline. Every field has a safe default (withDefaults).
type Config struct {
	Enabled bool
	// QueueSize is the Stage 0 channel; a full channel drops and counts.
	QueueSize int
	// BatchRows / FlushInterval bound the Stage 1 micro-batch.
	BatchRows     int
	FlushInterval time.Duration
	// MaxResponseBytes is how much of a response a capturing forward keeps.
	MaxResponseBytes int
	// MemoryBudgetBytes bounds the response buffers held per replica.
	MemoryBudgetBytes int64
	// PreviewBytes is what a request keeps when the budget is exhausted.
	PreviewBytes int
	// OutboxMaxBytes stops Stage 1 inserting above it (counted drops).
	OutboxMaxBytes int64
	// PolicyTTL is how long a per-org decision is cached.
	PolicyTTL time.Duration
	// UploadWorkers, UploadInterval, MaxAttempts drive Stage 2.
	UploadWorkers  int
	UploadInterval time.Duration
	MaxAttempts    int
	// PlatformQuotaBytes is informational (shown in the console).
	PlatformQuotaBytes int64
	// DefaultRetentionDays applies when a settings row has none.
	DefaultRetentionDays int
	// AllowPrivateEndpoints admits http and loopback/private/link-local
	// organization endpoints (CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS,
	// local MinIO only). Off, an endpoint must be https on a public host.
	AllowPrivateEndpoints bool
}

func (c Config) withDefaults() Config {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.QueueSize, 2048)
	def(&c.BatchRows, 50)
	def(&c.MaxResponseBytes, 8<<20)
	def(&c.PreviewBytes, 64<<10)
	def(&c.UploadWorkers, 4)
	def(&c.MaxAttempts, 50)
	def(&c.DefaultRetentionDays, 90)
	if c.MaxResponseBytes > 64<<20 {
		c.MaxResponseBytes = 64 << 20
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 250 * time.Millisecond
	}
	if c.MemoryBudgetBytes <= 0 {
		c.MemoryBudgetBytes = 256 << 20
	}
	if c.OutboxMaxBytes <= 0 {
		c.OutboxMaxBytes = 20 << 30
	}
	if c.PolicyTTL <= 0 {
		c.PolicyTTL = 30 * time.Second
	}
	if c.UploadInterval <= 0 {
		c.UploadInterval = 2 * time.Second
	}
	return c
}

// Service is the capture pipeline: policy, Stage 0 (Enqueue) and Stage 1
// (the writer goroutine). Stage 2 is Uploader.
type Service struct {
	cfg      Config
	repo     Repository
	features FeatureChecker
	stores   StoreFactory
	cipher   Cipher
	log      zerolog.Logger

	ch     chan Event
	budget atomic.Int64

	polMu  sync.Mutex
	policy map[uint]policyEntry
	// polGen is bumped by Invalidate; a load that started before a bump
	// must not write its (possibly stale) result to the caches.
	polGen map[uint]uint64
	// policyLoads collapses concurrent cache misses of one org into a single
	// load, so an outage costs one lookup (and one failure) per org at a time.
	policyLoads singleflight.Group
	// dests caches the writer's per-org destination lookups (prefix and
	// bucket) for PolicyTTL; Invalidate clears it with the policy.
	destMu sync.Mutex
	dests  map[uint]destEntry

	dropMu sync.Mutex
	drops  map[uint]int64

	metrics Metrics

	outboxFull atomic.Bool
	stop       chan struct{}
	done       chan struct{}
	started    atomic.Bool
	stopOnce   sync.Once
	// drainDeadline bounds the shutdown drain; drainIdle is how long the
	// queue must stay empty before the drain ends early.
	drainDeadline time.Duration
	drainIdle     time.Duration
}

// destEntry is a cached destination lookup; err is a cached failure
// (ErrNotFound included), held for destFailTTL so a slow or missing lookup
// cannot stall the single writer event after event.
type destEntry struct {
	prefix, bucket string
	err            error
	at             time.Time
}

const (
	destLookupTimeout = time.Second
	// policyLoadTimeout bounds a policy load. The load runs detached from the
	// request that triggered it, so one client disconnecting cannot fail (and
	// cache as failed) the policy of its whole organization.
	policyLoadTimeout = 2 * time.Second
	destFailTTL       = 5 * time.Second
)

type policyEntry struct {
	settings Settings
	featOn   bool
	hasDest  bool
	dest     destEntry // the destination read by the load, when hasDest
	// failed marks a load that errored: held for destFailTTL, it answers "do
	// not capture" without touching the database again on every request.
	failed bool
	at     time.Time
}

// Metrics are the pipeline counters (exported to Prometheus by the runtime).
type Metrics struct {
	Enqueued      atomic.Int64
	DroppedFull   atomic.Int64
	DroppedOutbox atomic.Int64
	DroppedBuild  atomic.Int64
	// DroppedDestination counts org-destination records dropped because the
	// destination could not be resolved when the record was built.
	DroppedDestination atomic.Int64
	// DroppedShutdown counts records still queued when the shutdown drain
	// deadline passed; kept apart from DroppedFull so a short drain window
	// is not mistaken for an undersized queue.
	DroppedShutdown atomic.Int64
	// PolicyFailures counts policy loads that failed (requests then served
	// without capture). Loads are collapsed per org and a failure is held for
	// destFailTTL, so an outage adds about one per org per destFailTTL.
	PolicyFailures atomic.Int64
	Staged         atomic.Int64
	Uploaded       atomic.Int64
	UploadFailures atomic.Int64
	DeadLettered   atomic.Int64
	BudgetOmitted  atomic.Int64
	// RetentionFailures counts object deletes (retention and purge) that
	// failed; their index rows were kept for a retry.
	RetentionFailures atomic.Int64
}

// NewService builds the pipeline. repo nil means capture is unavailable.
func NewService(cfg Config, repo Repository, features FeatureChecker, stores StoreFactory, cipher Cipher, log zerolog.Logger) *Service {
	cfg = cfg.withDefaults()
	s := &Service{cfg: cfg, repo: repo, features: features, stores: stores, cipher: cipher,
		log: log.With().Str("component", "capture").Logger(), ch: make(chan Event, cfg.QueueSize),
		policy: map[uint]policyEntry{}, polGen: map[uint]uint64{}, dests: map[uint]destEntry{}, drops: map[uint]int64{}, stop: make(chan struct{}),
		done: make(chan struct{}), drainDeadline: 5 * time.Second, drainIdle: 200 * time.Millisecond}
	s.budget.Store(cfg.MemoryBudgetBytes)
	return s
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

// MetricsSnapshot exposes the counters.
func (s *Service) MetricsSnapshot() *Metrics { return &s.metrics }

// Available reports whether capture can run at all on this deployment.
func (s *Service) Available() bool { return s != nil && s.cfg.Enabled && s.repo != nil }

// Decide resolves the per-request policy for an organization. It reads a
// 30-second cache so the check on every inference request is a map lookup; an
// error resolves to "do not capture".
func (s *Service) Decide(ctx context.Context, orgID uint, memberChoice string, tagged bool) Decision {
	if !s.Available() || orgID == 0 {
		return Decision{}
	}
	e, ok := s.cachedPolicy(orgID)
	if !ok {
		ch := s.policyLoads.DoChan(fmt.Sprint(orgID), func() (v any, _ error) {
			if e, ok := s.cachedPolicy(orgID); ok {
				return e, nil
			}
			s.polMu.Lock()
			gen := s.polGen[orgID]
			s.polMu.Unlock()
			e := policyEntry{failed: true, at: time.Now()}
			// singleflight re-panics on its own goroutine, out of reach of
			// the request's recovery middleware: turn a panic into a failure.
			defer func() {
				if r := recover(); r != nil {
					s.metrics.PolicyFailures.Add(1)
					s.log.Error().Interface("panic", r).Uint("org", orgID).Msg("capture policy load panicked; not capturing")
					s.storePolicy(orgID, gen, e)
					v = e
				}
			}()
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), policyLoadTimeout)
			defer cancel()
			loaded, err := s.loadPolicy(lctx, orgID)
			if err != nil {
				s.metrics.PolicyFailures.Add(1)
				s.log.Warn().Err(err).Uint("org", orgID).Msg("capture policy unavailable; not capturing")
			} else {
				e = loaded
			}
			s.storePolicy(orgID, gen, e)
			return e, nil
		})
		select {
		case r := <-ch:
			e = r.Val.(policyEntry)
		case <-ctx.Done():
			// This caller gave up; the shared load still completes and caches.
			return Decision{}
		}
	}
	if e.failed {
		return Decision{}
	}
	return Decide(e.featOn, e.settings, e.hasDest, memberChoice, tagged)
}

func (s *Service) cachedPolicy(orgID uint) (policyEntry, bool) {
	s.polMu.Lock()
	defer s.polMu.Unlock()
	e, ok := s.policy[orgID]
	ttl := s.cfg.PolicyTTL
	if e.failed {
		ttl = min(ttl, destFailTTL)
	}
	if !ok || time.Since(e.at) > ttl {
		return policyEntry{}, false
	}
	return e, true
}

func (s *Service) loadPolicy(ctx context.Context, orgID uint) (policyEntry, error) {
	e := policyEntry{at: time.Now()}
	if s.features != nil {
		on, err := s.features.FeatureEnabled(ctx, orgID, FeatureKey)
		if err != nil {
			return e, err
		}
		e.featOn = on
	}
	if e.featOn {
		st, err := s.repo.GetSettings(ctx, orgID)
		switch {
		case errors.Is(err, ErrNotFound):
			st = DefaultSettings(orgID)
		case err != nil:
			return e, err
		}
		e.settings = st
		// Only a missing row means "platform bucket". Any other failure fails
		// the load like a settings error, so a transient error never caches a
		// decision that sends an org's data to the platform bucket.
		d, err := s.repo.GetDestination(ctx, orgID)
		switch {
		case err == nil:
			e.hasDest = true
			e.dest = destEntry{prefix: d.Prefix, bucket: d.Bucket, at: e.at}
		case !errors.Is(err, ErrNotFound):
			return e, err
		}
	}
	return e, nil
}

// storePolicy caches a load's result unless Invalidate ran since the load
// read its generation (the result may predate the write that invalidated).
func (s *Service) storePolicy(orgID uint, gen uint64, e policyEntry) {
	s.polMu.Lock()
	defer s.polMu.Unlock()
	if s.polGen[orgID] != gen {
		return
	}
	s.policy[orgID] = e
	if e.hasDest {
		s.storeDest(orgID, e.dest)
	}
}

// Invalidate drops an organization's cached policy (settings, destination or
// feature writes call it; other replicas follow within PolicyTTL).
func (s *Service) Invalidate(orgID uint) {
	if s == nil {
		return
	}
	s.polMu.Lock()
	delete(s.policy, orgID)
	s.polGen[orgID]++
	s.polMu.Unlock()
	// A request after this write starts a fresh load instead of joining one
	// that read the database before it.
	s.policyLoads.Forget(fmt.Sprint(orgID))
	s.destMu.Lock()
	delete(s.dests, orgID)
	s.destMu.Unlock()
}

func (s *Service) storeDest(orgID uint, e destEntry) {
	s.destMu.Lock()
	s.dests[orgID] = e
	s.destMu.Unlock()
}

// orgDestination resolves the prefix and bucket of an organization's own
// destination for the writer: from the cache, else one lookup bounded by
// destLookupTimeout. A failure is cached briefly and returned — the caller
// must not build a key without the organization's prefix.
func (s *Service) orgDestination(orgID uint) (prefix, bucket string, err error) {
	s.destMu.Lock()
	e, ok := s.dests[orgID]
	s.destMu.Unlock()
	if ok {
		ttl := s.cfg.PolicyTTL
		if e.err != nil {
			ttl = min(ttl, destFailTTL)
		}
		if time.Since(e.at) <= ttl {
			return e.prefix, e.bucket, e.err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), destLookupTimeout)
	defer cancel()
	d, err := s.repo.GetDestination(ctx, orgID)
	e = destEntry{at: time.Now()}
	if err != nil {
		e.err = fmt.Errorf("organization destination unavailable: %w", err)
	} else {
		e.prefix, e.bucket = d.Prefix, d.Bucket
	}
	s.storeDest(orgID, e)
	return e.prefix, e.bucket, e.err
}

// ReserveResponse takes weight from the per-replica memory budget for one
// capturing forward. ok=false means the budget is exhausted: the forward keeps
// only PreviewBytes and the record says response.omitted.
func (s *Service) ReserveResponse() (bytes int, ok bool) {
	want := int64(s.cfg.MaxResponseBytes)
	for {
		cur := s.budget.Load()
		if cur < want {
			s.metrics.BudgetOmitted.Add(1)
			return s.cfg.PreviewBytes, false
		}
		if s.budget.CompareAndSwap(cur, cur-want) {
			return s.cfg.MaxResponseBytes, true
		}
	}
}

// ReleaseResponse returns weight taken by ReserveResponse.
func (s *Service) ReleaseResponse(n int64) {
	if n > 0 {
		s.budget.Add(n)
	}
}

// Enqueue is Stage 0: a non-blocking send. A full queue drops the event and
// counts it per organization, logging the first drop and every 1,000th.
func (s *Service) Enqueue(ev Event) bool {
	if !s.Available() {
		s.ReleaseResponse(ev.ReservedBytes)
		return false
	}
	select {
	case s.ch <- ev:
		s.metrics.Enqueued.Add(1)
		return true
	default:
		s.ReleaseResponse(ev.ReservedBytes)
		n := s.metrics.DroppedFull.Add(1)
		s.countDrop(ev.OrganizationID)
		if n == 1 || n%1000 == 0 {
			s.log.Warn().Int64("dropped_total", n).Uint("org", ev.OrganizationID).Msg("capture queue full; record dropped (counted)")
		}
		return false
	}
}

func (s *Service) countDrop(orgID uint) {
	s.dropMu.Lock()
	s.drops[orgID]++
	s.dropMu.Unlock()
}

// Start runs the Stage 1 writer.
func (s *Service) Start() {
	if !s.Available() || !s.started.CompareAndSwap(false, true) {
		return
	}
	go s.run()
	s.log.Info().Int("queue", s.cfg.QueueSize).Int("max_response_bytes", s.cfg.MaxResponseBytes).Msg("capture writer started")
}

// Stop drains the queue into the outbox: it keeps reading until the queue
// has stayed empty for drainIdle (in-flight requests finishing after the HTTP
// server stopped accepting still land) or drainDeadline (5 s) passes. Safe to
// call more than once.
func (s *Service) Stop() {
	if !s.started.Load() {
		return
	}
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
}

func (s *Service) run() {
	defer close(s.done)
	ticker := time.NewTicker(s.cfg.FlushInterval)
	defer ticker.Stop()
	sizeTicker := time.NewTicker(time.Minute)
	defer sizeTicker.Stop()
	s.checkOutboxSize()
	batch := make([]Event, 0, s.cfg.BatchRows)
	flush := func() {
		if len(batch) > 0 {
			s.writeBatch(batch)
			batch = batch[:0]
		}
		s.flushDrops()
	}
	for {
		select {
		case ev := <-s.ch:
			batch = append(batch, ev)
			if len(batch) >= s.cfg.BatchRows {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-sizeTicker.C:
			s.checkOutboxSize()
		case <-s.stop:
			s.drain(&batch, flush)
			return
		}
	}
}

// drain reads the queue until it has been empty for drainIdle or the
// deadline passes, then flushes. Whatever is still queued at the deadline is
// counted as dropped.
func (s *Service) drain(batch *[]Event, flush func()) {
	deadline := time.NewTimer(s.drainDeadline)
	defer deadline.Stop()
	idle := time.NewTimer(s.drainIdle)
	defer idle.Stop()
drain:
	for {
		select {
		case ev := <-s.ch:
			*batch = append(*batch, ev)
			if len(*batch) >= s.cfg.BatchRows {
				flush()
			}
			idle.Reset(s.drainIdle) // go >= 1.23: Reset never leaves a stale tick
		case <-idle.C:
			break drain
		case <-deadline.C:
			s.dropQueued()
			break drain
		}
	}
	flush()
}

// dropQueued counts whatever is still queued when the drain deadline passes.
func (s *Service) dropQueued() {
	n := 0
	for {
		select {
		case ev := <-s.ch:
			s.ReleaseResponse(ev.ReservedBytes)
			s.metrics.DroppedShutdown.Add(1)
			s.countDrop(ev.OrganizationID)
			n++
		default:
			if n > 0 {
				s.log.Warn().Int("dropped", n).Msg("capture drain deadline reached; queued records dropped (counted)")
			}
			return
		}
	}
}

func (s *Service) checkOutboxSize() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := s.repo.OutboxBytes(ctx)
	if err != nil {
		return
	}
	s.outboxFull.Store(n > s.cfg.OutboxMaxBytes)
}

// writeBatch is Stage 1: build (reassemble, redact, split, gzip) and insert.
func (s *Service) writeBatch(events []Event) {
	built := make([]Built, 0, len(events))
	for _, ev := range events {
		b, err := s.build(ev)
		s.ReleaseResponse(ev.ReservedBytes)
		if err != nil {
			s.metrics.DroppedBuild.Add(1)
			s.countDrop(ev.OrganizationID)
			s.log.Warn().Err(err).Str("execution_id", ev.ExecutionID).Msg("capture record could not be built; dropped (counted)")
			continue
		}
		built = append(built, b)
	}
	if len(built) == 0 {
		return
	}
	if s.outboxFull.Load() {
		for _, b := range built {
			s.metrics.DroppedOutbox.Add(1)
			s.countDrop(b.OrganizationID)
		}
		s.log.Warn().Int("rows", len(built)).Msg("capture outbox over its byte bound; batch dropped (counted)")
		return
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = s.repo.InsertOutbox(ctx, built)
		cancel()
		if err == nil {
			s.metrics.Staged.Add(int64(len(built)))
			return
		}
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
		}
	}
	for _, b := range built {
		s.metrics.DroppedOutbox.Add(1)
		s.countDrop(b.OrganizationID)
	}
	s.log.Warn().Err(err).Int("rows", len(built)).Msg("capture outbox insert failed; batch dropped (counted)")
}

func (s *Service) build(ev Event) (Built, error) {
	prefix, bucket := "", ""
	if s.stores != nil {
		if ev.Decision.Destination == DestinationOrg {
			var err error
			if prefix, bucket, err = s.orgDestination(ev.OrganizationID); err != nil {
				// Never fall back to an unprefixed key: the record would land
				// outside the organization's prefix (or fail upload forever).
				s.metrics.DroppedDestination.Add(1)
				return Built{}, err
			}
		} else if p := s.stores.Platform(); p != nil {
			prefix, bucket = p.Prefix(), p.Bucket()
		}
	}
	return Build(ev, prefix, bucket)
}

func (s *Service) flushDrops() {
	s.dropMu.Lock()
	if len(s.drops) == 0 {
		s.dropMu.Unlock()
		return
	}
	drops := s.drops
	s.drops = map[uint]int64{}
	s.dropMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.repo.AddDropped(ctx, drops); err != nil {
		s.log.Debug().Err(err).Msg("capture drop counters not persisted")
	}
}

// ── settings and destinations ───────────────────────────────────────────────

// Settings returns an organization's settings (defaults when never saved) and
// whether the feature is on.
func (s *Service) Settings(ctx context.Context, orgID uint) (Settings, bool, error) {
	if s.repo == nil {
		return Settings{}, false, errors.New("capture is not available on this deployment")
	}
	on := false
	if s.features != nil {
		var err error
		if on, err = s.features.FeatureEnabled(ctx, orgID, FeatureKey); err != nil {
			return Settings{}, false, err
		}
	}
	st, err := s.repo.GetSettings(ctx, orgID)
	if errors.Is(err, ErrNotFound) {
		return DefaultSettings(orgID), on, nil
	}
	return st, on, err
}

// UpdateSettings validates and stores settings.
func (s *Service) UpdateSettings(ctx context.Context, st Settings) (Settings, error) {
	if s.repo == nil {
		return Settings{}, errors.New("capture is not available on this deployment")
	}
	if st.DefaultTags == nil {
		st.DefaultTags = []string{}
	}
	if err := st.Validate(); err != nil {
		return Settings{}, err
	}
	out, err := s.repo.UpsertSettings(ctx, st)
	s.Invalidate(st.OrganizationID)
	return out, err
}

func destinationAAD(orgID uint) string { return fmt.Sprintf("org:%d:capture-destination", orgID) }

// Destination returns an organization's destination without its secret.
func (s *Service) Destination(ctx context.Context, orgID uint) (Destination, error) {
	if s.repo == nil {
		return Destination{}, ErrNotFound
	}
	return s.repo.GetDestination(ctx, orgID)
}

// SetDestination encrypts the secret and stores the destination. An empty
// secret on an existing destination keeps the stored one.
func (s *Service) SetDestination(ctx context.Context, d Destination) (Destination, error) {
	if s.repo == nil {
		return Destination{}, errors.New("capture is not available on this deployment")
	}
	existing, err := s.repo.GetDestination(ctx, d.OrganizationID)
	hasExisting := err == nil
	d.Bucket = strings.TrimSpace(d.Bucket)
	d.AccessKeyID = strings.TrimSpace(d.AccessKeyID)
	d.Prefix = strings.Trim(strings.TrimSpace(d.Prefix), "/")
	d.Endpoint = strings.TrimSpace(d.Endpoint)
	d.Region = strings.TrimSpace(d.Region)
	if d.Region == "" {
		d.Region = "us-east-1"
	}
	// The page shows the key id masked; an update that leaves it empty keeps
	// the stored one, as an empty secret does.
	if d.AccessKeyID == "" && hasExisting {
		d.AccessKeyID = existing.AccessKeyID
	}
	if err := d.Validate(!hasExisting); err != nil {
		return Destination{}, err
	}
	if err := ValidateEndpoint(d.Endpoint, s.cfg.AllowPrivateEndpoints); err != nil {
		return Destination{}, err
	}
	if d.SecretAccessKey != "" {
		if s.cipher == nil {
			return Destination{}, errors.New("no at-rest cipher is configured (TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY); destination secrets cannot be stored")
		}
		ct, keyID, err := s.cipher.Encrypt(d.SecretAccessKey, destinationAAD(d.OrganizationID))
		if err != nil {
			return Destination{}, err
		}
		d.SecretCiphertext, d.KeyID = ct, keyID
	} else {
		d.SecretCiphertext, d.KeyID = existing.SecretCiphertext, existing.KeyID
	}
	d.SecretAccessKey = ""
	d.VerifiedAt, d.LastError = nil, nil
	if err := s.repo.UpsertDestination(ctx, d); err != nil {
		return Destination{}, err
	}
	s.Invalidate(d.OrganizationID)
	return s.repo.GetDestination(ctx, d.OrganizationID)
}

// DeleteDestination returns the organization to the platform bucket.
func (s *Service) DeleteDestination(ctx context.Context, orgID uint) error {
	if s.repo == nil {
		return ErrNotFound
	}
	err := s.repo.DeleteDestination(ctx, orgID)
	s.Invalidate(orgID)
	return err
}

// Decrypted fills SecretAccessKey from the stored ciphertext.
func (s *Service) Decrypted(d Destination) (Destination, error) {
	if s.cipher == nil {
		return d, errors.New("no at-rest cipher is configured")
	}
	secret, err := s.cipher.Decrypt(d.KeyID, d.SecretCiphertext, destinationAAD(d.OrganizationID))
	if err != nil {
		return d, fmt.Errorf("decrypt destination secret: %w", err)
	}
	d.SecretAccessKey = secret
	return d, nil
}

// VerifyDestination writes, reads and deletes a probe object and records the
// outcome on the destination.
func (s *Service) VerifyDestination(ctx context.Context, orgID uint) (Destination, error) {
	d, err := s.repo.GetDestination(ctx, orgID)
	if err != nil {
		return Destination{}, err
	}
	probeErr := s.probe(ctx, d)
	now := time.Now().UTC()
	var lastErr *string
	var verified time.Time
	if probeErr != nil {
		// The organization sees only the generic message and a stable code:
		// the raw error can quote the endpoint's hosts and response bodies.
		s.log.Warn().Err(probeErr).Uint("org", orgID).Str("code", ProbeErrorCode(probeErr)).Msg("capture destination probe failed")
		probeErr = newProbeError(probeErr)
		msg := probeErr.Error()
		lastErr = &msg
	} else {
		verified = now
	}
	if err := s.repo.MarkDestinationVerified(ctx, orgID, verified, lastErr); err != nil {
		return Destination{}, err
	}
	out, err := s.repo.GetDestination(ctx, orgID)
	if err != nil {
		return Destination{}, err
	}
	if probeErr != nil {
		return out, probeErr
	}
	return out, nil
}

func (s *Service) probe(ctx context.Context, d Destination) error {
	if s.stores == nil {
		return probeStage{"setup", errors.New("object storage is not available")}
	}
	dd, err := s.Decrypted(d)
	if err != nil {
		return probeStage{"setup", err}
	}
	store, err := s.stores.ForDestination(ctx, dd)
	if err != nil {
		return probeStage{"setup", err}
	}
	key := joinKey(store.Prefix(), fmt.Sprintf("org=%d/_tokamak_probe_%d", d.OrganizationID, time.Now().UnixNano()))
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := store.Put(pctx, key, []byte("tokamak capture probe"), "text/plain", ""); err != nil {
		return probeStage{"put", err}
	}
	if _, err := store.Get(pctx, key); err != nil {
		return probeStage{"get", err}
	}
	if err := store.Delete(pctx, key); err != nil {
		return probeStage{"delete", err}
	}
	return nil
}

// probeStage is a raw probe failure, tagged with the step that failed. It is
// logged server-side and never shown to the organization.
type probeStage struct {
	stage string
	err   error
}

func (p probeStage) Error() string { return p.stage + ": " + p.err.Error() }
func (p probeStage) Unwrap() error { return p.err }

// ProbeError is what the organization sees when the verify probe fails: a
// fixed message, the failing step and a stable code. It never carries the
// underlying error text, which can quote internal hosts or response bodies.
type ProbeError struct {
	Stage string
	Code  string
}

func (e *ProbeError) Error() string {
	return fmt.Sprintf("destination probe failed at %s (%s): check bucket, region, credentials and endpoint", e.Stage, e.Code)
}

func newProbeError(err error) error {
	stage := "setup"
	var ps probeStage
	if errors.As(err, &ps) {
		stage = ps.stage
	}
	return &ProbeError{Stage: stage, Code: ProbeErrorCode(err)}
}

var errorCodeShape = regexp.MustCompile(`^[A-Za-z0-9._\-]{1,64}$`)

// ProbeErrorCode classifies a probe failure into a short, safe code: the S3
// error code when the endpoint answered with one (AccessDenied, NoSuchBucket,
// SignatureDoesNotMatch, ...), else endpoint_blocked, timeout, decrypt or
// network.
func ProbeErrorCode(err error) string {
	var coded interface{ ErrorCode() string }
	switch {
	case errors.Is(err, ErrEndpointBlocked):
		return "endpoint_blocked"
	case errors.Is(err, ErrInvalid):
		return "invalid_destination"
	case errors.As(err, &coded) && errorCodeShape.MatchString(coded.ErrorCode()):
		return coded.ErrorCode()
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(err.Error(), "decrypt destination secret"), strings.Contains(err.Error(), "no at-rest cipher"):
		return "secret_unavailable"
	}
	return "network"
}

// StoreFor resolves the object store records of an organization live in.
func (s *Service) StoreFor(ctx context.Context, orgID uint, provider string) (ObjectStore, error) {
	if s.stores == nil {
		return nil, errors.New("object storage is not available")
	}
	if provider == DestinationOrg {
		d, err := s.repo.GetDestination(ctx, orgID)
		if err != nil {
			return nil, err
		}
		dd, err := s.Decrypted(d)
		if err != nil {
			return nil, err
		}
		return s.stores.ForDestination(ctx, dd)
	}
	p := s.stores.Platform()
	if p == nil {
		return nil, errors.New("the platform capture bucket is not configured")
	}
	return p, nil
}

// Stats returns an organization's counters.
func (s *Service) Stats(ctx context.Context, orgID uint) (Stats, error) {
	if s.repo == nil {
		return Stats{}, nil
	}
	return s.repo.Stats(ctx, orgID)
}

// RetryDeadLetters re-queues an organization's dead letters.
func (s *Service) RetryDeadLetters(ctx context.Context, orgID uint) (int64, error) {
	if s.repo == nil {
		return 0, nil
	}
	return s.repo.RetryDeadLetters(ctx, orgID)
}

// Repo exposes the repository to the sibling jobs and read handlers.
func (s *Service) Repo() Repository { return s.repo }

// CipherAvailable reports whether destination secrets can be stored.
func (s *Service) CipherAvailable() bool { return s != nil && s.cipher != nil }
