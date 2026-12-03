package capture

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Export formats (docs §7).
const (
	FormatATIF     = "atif"
	FormatTRL      = "trl"
	FormatShareGPT = "sharegpt"
	FormatLeRobot  = "lerobot"
	FormatNative   = "native"
)

// ExportFilters are flags, never deletions.
type ExportFilters struct {
	ResolvedOnly         bool `json:"resolved_only"`
	MaxTurns             int  `json:"max_turns"`
	MaxTokens            int  `json:"max_tokens"`
	DropLimitExits       bool `json:"drop_limit_exits"`
	OnePerTask           bool `json:"one_per_task"`
	StripEphemeralSystem bool `json:"strip_ephemeral_system"`
}

// ExportRequest is what an admin asks for.
type ExportRequest struct {
	From        time.Time     `json:"from"`
	To          time.Time     `json:"to"`
	Tags        []string      `json:"tags"`
	UserIDs     []string      `json:"user_ids"`
	SessionKeys []string      `json:"session_keys,omitempty"`
	Format      string        `json:"format"`
	Filters     ExportFilters `json:"filters"`
	// Media is ref (typed blob references, default), inline (data URIs) or omit.
	Media       string `json:"media"`
	Annotations bool   `json:"annotations"`
	// SubjectUserID makes the export a member's own (scope self): only that
	// user's records are selected and written, even from a session another
	// person also wrote to. Server-set from the caller, never bound from a
	// request body, and stored in its own column rather than in request.
	SubjectUserID string `json:"-"`
}

// Export scopes.
const (
	// ExportScopeOrg is an administrator's export of the organization's data.
	ExportScopeOrg = "org"
	// ExportScopeSelf is a member's export of the requests they sent.
	ExportScopeSelf = "self"
)

// ExportFile is one object an export wrote.
type ExportFile struct {
	Name  string `json:"name"`
	Key   string `json:"key"`
	Bytes int64  `json:"bytes"`
	URL   string `json:"url,omitempty"`
	// Served is set when the store cannot presign (local storage): the HTTP
	// layer then links URL to its own authenticated download route.
	Served bool `json:"-"`
}

// Export is one export job.
type Export struct {
	ID              string        `json:"id"`
	OrganizationID  uint          `json:"-"`
	Format          string        `json:"format"`
	State           string        `json:"state"`
	Request         ExportRequest `json:"request"`
	StorageProvider string        `json:"storage_provider"`
	ObjectPrefix    string        `json:"object_prefix"`
	// Scope is ExportScopeOrg or ExportScopeSelf; SubjectUserID is the
	// member a self export is limited to.
	Scope         string `json:"scope"`
	SubjectUserID string `json:"subject_user_id,omitempty"`
	// CreatedByEmail names who asked for the export (read side only).
	CreatedByEmail string       `json:"created_by_email,omitempty"`
	Files          []ExportFile `json:"files"`
	Sessions       int          `json:"sessions"`
	Steps          int          `json:"steps"`
	// Skipped counts records the export selected but could not read back
	// from the bucket (object missing, unreadable, undecodable). They are
	// left out of the dataset; an export that skipped everything fails.
	Skipped    int        `json:"skipped"`
	Bytes      int64      `json:"bytes"`
	Error      *string    `json:"error"`
	CreatedBy  *uint      `json:"-"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	// LeaseUntil is the lease a claimant holds on a running export. It is the
	// fencing token: renewals and FinishExport match on the exact value, so a
	// worker whose lease was reclaimed cannot write over the new claimant.
	LeaseUntil *time.Time `json:"-"`
}

// Validate normalises and checks an export request.
func (r *ExportRequest) Validate() error {
	switch r.Format {
	case "":
		r.Format = FormatATIF
	case FormatATIF, FormatTRL, FormatShareGPT, FormatLeRobot, FormatNative:
	default:
		return invalid("format must be atif, trl, sharegpt, lerobot or native")
	}
	switch r.Media {
	case "":
		r.Media = "ref"
	case "ref", "inline", "omit":
	default:
		return invalid("media must be ref, inline or omit")
	}
	if r.To.IsZero() {
		r.To = time.Now().UTC()
	}
	if r.From.IsZero() {
		r.From = r.To.AddDate(0, 0, -30)
	}
	if !r.To.After(r.From) {
		return invalid("to must be after from")
	}
	if r.Filters.MaxTurns < 0 || r.Filters.MaxTokens < 0 {
		return invalid("max_turns and max_tokens must not be negative")
	}
	if r.Tags == nil {
		r.Tags = []string{}
	}
	if r.UserIDs == nil {
		r.UserIDs = []string{}
	}
	return nil
}

func newExportID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "cex_" + hex.EncodeToString(b)
}

// CreateExport queues an export. It lands in the organization's current
// destination.
func (s *Service) CreateExport(ctx context.Context, orgID uint, req ExportRequest, by *uint) (Export, error) {
	br, err := s.browse()
	if err != nil {
		return Export{}, err
	}
	if err := req.Validate(); err != nil {
		return Export{}, err
	}
	// An administrator's export is the organization's: a subject is only
	// ever set by CreateSelfExport.
	req.SubjectUserID = ""
	e, err := s.newExport(ctx, orgID, req, by)
	if err != nil {
		return Export{}, err
	}
	if err := br.CreateExport(ctx, e); err != nil {
		return Export{}, err
	}
	return e, nil
}

// newExport builds a queued export row for a validated request. It lands in
// the organization's current destination: only a missing row means the
// platform bucket; a transient lookup error fails the request rather than
// writing the organization's export to the platform.
func (s *Service) newExport(ctx context.Context, orgID uint, req ExportRequest, by *uint) (Export, error) {
	provider := DestinationPlatform
	switch _, err := s.repo.GetDestination(ctx, orgID); {
	case err == nil:
		provider = DestinationOrg
	case !errors.Is(err, ErrNotFound):
		return Export{}, fmt.Errorf("resolve export destination: %w", err)
	}
	scope := ExportScopeOrg
	if req.SubjectUserID != "" {
		scope = ExportScopeSelf
	}
	return Export{ID: newExportID(), OrganizationID: orgID, Format: req.Format, State: "queued", Request: req,
		StorageProvider: provider, Scope: scope, SubjectUserID: req.SubjectUserID, Files: []ExportFile{}, CreatedBy: by,
		CreatedAt: time.Now().UTC()}, nil
}

// Exports lists an organization's exports, newest first.
func (s *Service) Exports(ctx context.Context, orgID uint) ([]Export, error) {
	br, err := s.browse()
	if err != nil {
		return nil, err
	}
	return br.Exports(ctx, orgID, 50)
}

// ExportWithLinks returns one export with presigned download links.
func (s *Service) ExportWithLinks(ctx context.Context, orgID uint, id string, ttl time.Duration) (Export, error) {
	br, err := s.browse()
	if err != nil {
		return Export{}, err
	}
	e, err := br.Export(ctx, orgID, id)
	if err != nil {
		return Export{}, err
	}
	return s.withLinks(ctx, orgID, e, ttl), nil
}

// withLinks presigns a finished export's files.
func (s *Service) withLinks(ctx context.Context, orgID uint, e Export, ttl time.Duration) Export {
	if e.State == "done" {
		if store, err := s.StoreFor(ctx, orgID, e.StorageProvider); err == nil {
			for i := range e.Files {
				url, err := store.Presign(ctx, e.Files[i].Key, ttl)
				e.Files[i].URL, e.Files[i].Served = url, errors.Is(err, ErrPresignUnsupported)
			}
		}
	}
	return e
}

// ExportPreview is the count an export request would produce.
type ExportPreview struct {
	Sessions    int   `json:"sessions"`
	Steps       int   `json:"steps"`
	Labelled    int   `json:"labelled"`
	ApproxBytes int64 `json:"approx_bytes"`
	// UpperBound is true when a filter the index cannot answer (max_tokens,
	// drop_limit_exits, one_per_task) is set: the export applies it to the
	// bodies, so it can select fewer sessions than counted here.
	UpperBound bool `json:"upper_bound"`
	// MetadataOnly counts a member's own selected records that hold no
	// content (sent with --capture=metadata, or recorded in metadata-only
	// mode): an export skips them. Self scope only.
	MetadataOnly int `json:"metadata_only,omitempty"`
}

// approxStepBytes is the preview's per-step size estimate.
const approxStepBytes = 6 << 10

// PreviewExport counts sessions and steps an export would select (before
// the per-trajectory filters that need the bodies), in one aggregate query:
// the export dialog calls it on every (debounced) change.
func (s *Service) PreviewExport(ctx context.Context, orgID uint, req ExportRequest) (ExportPreview, error) {
	br, err := s.browse()
	if err != nil {
		return ExportPreview{}, err
	}
	if err := req.Validate(); err != nil {
		return ExportPreview{}, err
	}
	p, err := br.PreviewExport(ctx, orgID, req)
	if err != nil {
		return ExportPreview{}, err
	}
	p.ApproxBytes = int64(p.Steps) * approxStepBytes
	f := req.Filters
	p.UpperBound = f.MaxTokens > 0 || f.DropLimitExits || f.OnePerTask
	return p, nil
}

// ── the job ─────────────────────────────────────────────────────────────────

// Exporter runs queued exports one at a time per replica (row lease).
type Exporter struct {
	svc      *Service
	interval time.Duration
	// lease is how long a claim lasts without renewal; a running export
	// renews it every lease/3.
	lease time.Duration
	log   zerolog.Logger
	stop  chan struct{}
	done  chan struct{}
}

// NewExporter builds the export job.
func NewExporter(svc *Service, interval time.Duration, log zerolog.Logger) *Exporter {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &Exporter{svc: svc, interval: interval, lease: defaultExportLease, log: log.With().Str("component", "capture-export").Logger(),
		stop: make(chan struct{}), done: make(chan struct{})}
}

func (x *Exporter) Start() {
	if _, err := x.svc.browse(); err != nil || !x.svc.Available() {
		close(x.done)
		return
	}
	go func() {
		defer close(x.done)
		t := time.NewTicker(x.interval)
		defer t.Stop()
		for {
			for x.RunOnce(context.Background()) {
			}
			select {
			case <-t.C:
			case <-x.stop:
				return
			}
		}
	}()
}

func (x *Exporter) Stop() {
	select {
	case <-x.done:
		return
	default:
	}
	close(x.stop)
	<-x.done
}

const defaultExportLease = 30 * time.Minute

// errExportLeaseLost aborts a running export whose lease another worker took.
var errExportLeaseLost = errors.New("capture export lease lost")

// exportLease heartbeats one claimed export's lease until released. The held
// value changes on every renewal; it is what FinishExport fences on.
type exportLease struct {
	mu   sync.Mutex
	held time.Time
	lost bool
	stop chan struct{}
	done chan struct{}
}

func (l *exportLease) current() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held
}

// release stops the heartbeat, waits for it, and returns the lease held and
// whether it was lost.
func (l *exportLease) release() (time.Time, bool) {
	close(l.stop)
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held, l.lost
}

// holdLease renews e's lease every lease/3 with the value last held. A
// renewal that finds the lease gone (reclaimed), or a lease that runs out
// while renewals fail, cancels the run.
func (x *Exporter) holdLease(ctx context.Context, cancel context.CancelCauseFunc, br BrowseRepository, id string, held time.Time) *exportLease {
	l := &exportLease{held: held, stop: make(chan struct{}), done: make(chan struct{})}
	every := x.lease / 3
	if every <= 0 {
		every = time.Second
	}
	go func() {
		defer close(l.done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-l.stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
			}
			cur := l.current()
			c, cc := context.WithTimeout(ctx, every)
			next, err := br.RenewExport(c, id, cur, x.lease)
			cc()
			switch {
			case err != nil && time.Now().Before(cur):
				x.log.Warn().Err(err).Str("export", id).Msg("capture export lease not renewed; retrying")
				continue
			case err != nil || next == nil:
				l.mu.Lock()
				l.lost = true
				l.mu.Unlock()
				cancel(errExportLeaseLost)
				return
			}
			l.mu.Lock()
			l.held = *next
			l.mu.Unlock()
		}
	}()
	return l
}

// RunOnce claims and runs one export; it reports whether it found one.
func (x *Exporter) RunOnce(ctx context.Context) bool {
	br, err := x.svc.browse()
	if err != nil {
		return false
	}
	e, err := br.ClaimExport(ctx, x.lease)
	if err != nil || e == nil {
		return false
	}
	if e.LeaseUntil == nil {
		x.log.Warn().Str("export", e.ID).Msg("capture export claimed without a lease; skipped")
		return false
	}
	x.log.Info().Str("export", e.ID).Str("format", e.Format).Msg("capture export started")
	runCtx, cancel := context.WithCancelCause(ctx)
	lease := x.holdLease(runCtx, cancel, br, e.ID, *e.LeaseUntil)
	runErr := x.run(runCtx, e)
	held, lost := lease.release()
	cancel(nil)
	if lost {
		// Losing a lease is ordinary on N replicas: the row may have a new
		// claimant, and this run's result must not overwrite it.
		x.log.Info().Str("export", e.ID).Msg("capture export lease lost (reclaimed, or expired unrenewed); result not saved")
		return true
	}
	e.LeaseUntil = &held
	now := time.Now().UTC()
	e.FinishedAt = &now
	if runErr != nil {
		msg := runErr.Error()
		e.State, e.Error = "failed", &msg
		x.log.Warn().Err(runErr).Str("export", e.ID).Msg("capture export failed")
	} else {
		e.State = "done"
	}
	saved, err := br.FinishExport(ctx, *e)
	switch {
	case err != nil:
		x.log.Warn().Err(err).Str("export", e.ID).Msg("capture export state not saved")
	case !saved:
		x.log.Info().Str("export", e.ID).Msg("capture export lease lost before finish; result not saved")
	}
	return true
}

// Trajectory is one exportable session.
type Trajectory struct {
	Session    SessionRow
	Steps      []Step
	Annotation *Annotation
}

// Annotation is the machine-generated Insights summary of a session.
type Annotation struct {
	Summary string   `json:"summary"`
	Themes  []string `json:"themes"`
	Model   string   `json:"model"`
}

// AnnotationSource reads Insights summaries (optional on the repository).
type AnnotationSource interface {
	SessionAnnotation(ctx context.Context, orgID uint, sessionKey string) (*Annotation, error)
}

func (x *Exporter) run(ctx context.Context, e *Export) error {
	svc := x.svc
	if err := svc.selfExportStillAllowed(ctx, e); err != nil {
		return err
	}
	br, _ := svc.browse()
	store, err := svc.StoreFor(ctx, e.OrganizationID, e.StorageProvider)
	if err != nil {
		return err
	}
	sessions, err := br.ExportSessions(ctx, e.OrganizationID, e.Request, 20000)
	if err != nil {
		return err
	}
	e.ObjectPrefix = joinKey(store.Prefix(), fmt.Sprintf("org=%d/exports/%s", e.OrganizationID, e.ID))
	w := newExportWriter(ctx, store, e)
	seenTask := map[string]bool{}
	cache := newBlockCache()
	var lastSkip error
	read := 0 // records loaded from the bucket, whether or not a filter later kept their session
	subject := e.Request.SubjectUserID
	shared := map[string]bool{}
	if subject != "" {
		keys := make([]string, 0, len(sessions))
		for _, se := range sessions {
			keys = append(keys, se.SessionKey)
		}
		sharedKeys, err := br.SharedSessionKeys(ctx, e.OrganizationID, subject, keys)
		if err != nil {
			return err
		}
		for _, k := range sharedKeys {
			shared[k] = true
		}
	}
	for _, se := range sessions {
		var recs []Row
		if subject != "" {
			// A member's own export: their records only, whatever else the
			// session holds, and session facts recomputed from them.
			recs, err = br.UserSessionRecords(ctx, e.OrganizationID, se.SessionKey, subject, 2000)
			se = ownSession(se, recs, subject, shared[se.SessionKey])
		} else {
			recs, err = br.SessionRecords(ctx, e.OrganizationID, se.SessionKey, 2000)
		}
		if err != nil {
			return err
		}
		var envs []map[string]any
		for _, r := range recs {
			if r.ContentOmitted {
				continue
			}
			env, err := svc.loadEnvelope(ctx, store, e.OrganizationID, r.ObjectKey, cache)
			if err != nil {
				// Counted and logged, never silent: a dataset missing steps
				// must say so on the export row.
				e.Skipped++
				lastSkip = err
				if e.Skipped <= skipLogLimit {
					x.log.Warn().Err(err).Str("export", e.ID).Str("execution_id", r.ExecutionID).
						Str("object_key", r.ObjectKey).Msg("capture export skipped a record it could not read")
				}
				continue
			}
			envs = append(envs, env)
			read++
		}
		if len(envs) == 0 {
			continue
		}
		tr := Trajectory{Session: se, Steps: StepsFrom(envs)}
		if !keep(tr, e.Request.Filters, seenTask) {
			continue
		}
		if e.Request.Media != "ref" {
			resolveMedia(ctx, store, e.OrganizationID, &tr, e.Request.Media)
		}
		if e.Request.Annotations && subject == "" {
			if src, ok := svc.repo.(AnnotationSource); ok {
				tr.Annotation, _ = src.SessionAnnotation(ctx, e.OrganizationID, se.SessionKey)
			}
		}
		if err := w.add(tr); err != nil {
			return err
		}
		e.Sessions++
		e.Steps += len(tr.Steps)
	}
	if e.Skipped > 0 {
		x.log.Warn().Str("export", e.ID).Int("skipped", e.Skipped).Int("sessions", e.Sessions).
			Msg("capture export left records out of the dataset")
	}
	if e.Skipped > 0 && read == 0 {
		// Every selected record was unreadable: the dataset would be empty
		// with a clean state. Fail with the cause instead. Readable records
		// whose sessions a filter then dropped are not this case; that
		// export finishes done with its skipped count.
		return fmt.Errorf("every selected record was unreadable (%d skipped); last error: %w", e.Skipped, lastSkip)
	}
	return w.finish()
}

// skipLogLimit bounds per-record skip warnings for one export; the total is
// logged once at the end and stored on the row.
const skipLogLimit = 20

// keep applies the export flags to one trajectory.
func keep(tr Trajectory, f ExportFilters, seenTask map[string]bool) bool {
	if f.ResolvedOnly && (tr.Session.Resolved == nil || !*tr.Session.Resolved) {
		return false
	}
	if f.MaxTurns > 0 && len(tr.Steps) > f.MaxTurns {
		return false
	}
	if f.MaxTokens > 0 {
		total := 0
		for _, s := range tr.Steps {
			total += s.PromptTokens + s.CompletionTokens
		}
		if total > f.MaxTokens {
			return false
		}
	}
	if f.DropLimitExits && len(tr.Steps) > 0 {
		switch exitReason(tr.Steps[len(tr.Steps)-1]) {
		case "max_tokens", "length", "rate_limited", "model_context_window_exceeded":
			return false
		}
	}
	if f.OnePerTask {
		task := taskOf(tr.Session)
		if task != "" {
			if seenTask[task] {
				return false
			}
			seenTask[task] = true
		}
	}
	return true
}

func taskOf(se SessionRow) string {
	for _, t := range se.Tags {
		if strings.HasPrefix(t, "task:") {
			return t
		}
	}
	return ""
}

func exitReason(s Step) string {
	if s.ErrorClass != "" {
		return s.ErrorClass
	}
	return s.StopReason
}

// resolveMedia rewrites blob references in a trajectory's messages to data
// URIs (inline) or an omission marker (omit).
func resolveMedia(ctx context.Context, store ObjectStore, orgID uint, tr *Trajectory, mode string) {
	fix := func(v any) any {
		s, ok := v.(string)
		if !ok || !strings.HasPrefix(s, "tokamak-blob:") {
			return v
		}
		if mode == "omit" {
			return "[OMITTED:image]"
		}
		sha := strings.TrimPrefix(s, "tokamak-blob:")
		b, err := store.Get(ctx, BlobKey(store.Prefix(), orgID, sha))
		if err != nil {
			return s
		}
		return "data:application/octet-stream;base64," + encodeB64(b)
	}
	for i := range tr.Steps {
		for j := range tr.Steps[i].NewInput {
			parts, ok := tr.Steps[i].NewInput[j].Content.([]any)
			if !ok {
				continue
			}
			for _, p := range parts {
				pm, _ := p.(map[string]any)
				if iu, ok := pm["image_url"].(map[string]any); ok {
					iu["url"] = fix(iu["url"])
				}
			}
		}
	}
}

// ── output ──────────────────────────────────────────────────────────────────

// exportWriter writes parts (rolled at ~64 MiB), then the dataset card, then
// manifest.json LAST: a reader that finds the manifest finds every part.
type exportWriter struct {
	ctx      context.Context
	store    ObjectStore
	e        *Export
	part     int
	buf      bytes.Buffer
	gz       *gzip.Writer
	lerobot  *lerobotWriter
	episodes int
}

const partBytes = 64 << 20

func newExportWriter(ctx context.Context, store ObjectStore, e *Export) *exportWriter {
	w := &exportWriter{ctx: ctx, store: store, e: e}
	if e.Format == FormatLeRobot {
		w.lerobot = newLeRobotWriter(func(name string, body []byte, ct string) error { return w.put(name, body, ct, "") })
	} else {
		w.gz = gzip.NewWriter(&w.buf)
	}
	return w
}

func (w *exportWriter) add(tr Trajectory) error {
	if w.lerobot != nil {
		if err := w.lerobot.add(w.episodes, tr, w.e.Request.Filters.StripEphemeralSystem); err != nil {
			return err
		}
		w.episodes++
		return nil
	}
	var lines []any
	switch w.e.Format {
	case FormatATIF:
		lines = []any{toATIF(tr, w.e.Request.Filters.StripEphemeralSystem)}
	case FormatTRL:
		lines = toTRL(tr, w.e.Request.Filters.StripEphemeralSystem)
	case FormatShareGPT:
		lines = toShareGPT(tr, w.e.Request.Filters.StripEphemeralSystem)
	case FormatNative:
		for _, s := range tr.Steps {
			lines = append(lines, s.Envelope)
		}
	}
	w.episodes++
	enc := json.NewEncoder(w.gz)
	enc.SetEscapeHTML(false)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			return err
		}
	}
	if w.buf.Len() >= partBytes {
		return w.flushPart()
	}
	return nil
}

func (w *exportWriter) flushPart() error {
	if err := w.gz.Close(); err != nil {
		return err
	}
	name := fmt.Sprintf("data/part-%05d.jsonl.gz", w.part)
	if err := w.put(name, w.buf.Bytes(), "application/gzip", ""); err != nil {
		return err
	}
	w.part++
	w.buf.Reset()
	w.gz = gzip.NewWriter(&w.buf)
	return nil
}

func (w *exportWriter) put(name string, body []byte, ct, enc string) error {
	key := w.e.ObjectPrefix + "/" + name
	c, cancel := context.WithTimeout(w.ctx, 2*time.Minute)
	defer cancel()
	if err := w.store.Put(c, key, body, ct, enc); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	w.e.Files = append(w.e.Files, ExportFile{Name: name, Key: key, Bytes: int64(len(body))})
	w.e.Bytes += int64(len(body))
	return nil
}

func (w *exportWriter) finish() error {
	if w.lerobot != nil {
		if err := w.lerobot.finish(w.e); err != nil {
			return err
		}
	} else if w.episodes > 0 || w.part == 0 {
		if err := w.flushPart(); err != nil {
			return err
		}
	}
	if err := w.put("README.md", []byte(datasetCard(w.e)), "text/markdown", ""); err != nil {
		return err
	}
	manifest := map[string]any{"export_id": w.e.ID, "format": w.e.Format, "created_at": w.e.CreatedAt, "scope": exportScope(w.e),
		"sessions": w.e.Sessions, "steps": w.e.Steps, "skipped": w.e.Skipped, "request": w.e.Request, "files": w.e.Files,
		"schema": map[string]any{"tokamak_envelope_version": EnvelopeVersion, "atif": "ATIF-v1.8"}}
	if w.e.SubjectUserID != "" {
		manifest["subject_user_id"] = w.e.SubjectUserID
	}
	body, _ := json.MarshalIndent(manifest, "", "  ")
	return w.put("manifest.json", body, "application/json", "")
}
