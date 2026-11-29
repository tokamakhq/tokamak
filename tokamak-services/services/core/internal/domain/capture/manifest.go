package capture

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rs/zerolog"
)

// Manifester folds capture records into capture_sessions and writes one
// session manifest per changed session to the bucket (docs §4.7): the ordered
// record keys, tags, labels, telemetry counters and the governance fields a
// dataset card needs.
type Manifester struct {
	svc      *Service
	interval time.Duration
	log      zerolog.Logger
	since    time.Time
	stop     chan struct{}
	done     chan struct{}
}

// NewManifester builds the job.
func NewManifester(svc *Service, interval time.Duration, log zerolog.Logger) *Manifester {
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	return &Manifester{svc: svc, interval: interval, log: log.With().Str("component", "capture-manifest").Logger(),
		stop: make(chan struct{}), done: make(chan struct{})}
}

func (m *Manifester) Start() {
	if _, err := m.svc.browse(); err != nil || !m.svc.Available() {
		close(m.done)
		return
	}
	go func() {
		defer close(m.done)
		t := time.NewTicker(m.interval)
		defer t.Stop()
		for {
			m.Pass(context.Background())
			select {
			case <-t.C:
			case <-m.stop:
				return
			}
		}
	}()
}

func (m *Manifester) Stop() {
	select {
	case <-m.done:
		return
	default:
	}
	close(m.stop)
	<-m.done
}

// Pass folds and writes due manifests; it returns sessions folded and
// manifests written.
func (m *Manifester) Pass(ctx context.Context) (int64, int) {
	br, err := m.svc.browse()
	if err != nil {
		return 0, 0
	}
	started := time.Now().UTC()
	since := m.since
	if since.IsZero() {
		since = started.AddDate(0, 0, -MaxRetentionDays)
	}
	// A small overlap: a record whose upload committed during the last pass
	// is folded again, which the upsert makes harmless.
	folded, err := br.FoldSessions(ctx, since.Add(-2*time.Minute))
	if err != nil {
		m.log.Warn().Err(err).Msg("capture session fold failed")
		return 0, 0
	}
	m.since = started
	due, orgs, err := br.DueManifests(ctx, 200)
	if err != nil {
		m.log.Warn().Err(err).Msg("capture manifest scan failed")
		return folded, 0
	}
	written := 0
	for i, se := range due {
		if err := m.write(ctx, br, orgs[i], se); err != nil {
			m.log.Debug().Err(err).Str("session", se.SessionKey).Msg("capture manifest not written")
			continue
		}
		written++
	}
	return folded, written
}

func (m *Manifester) write(ctx context.Context, br BrowseRepository, orgID uint, se SessionRow) error {
	store, err := m.svc.StoreFor(ctx, orgID, se.StorageProvider)
	if err != nil {
		return err
	}
	recs, err := br.SessionRecords(ctx, orgID, se.SessionKey, 5000)
	if err != nil {
		return err
	}
	tel, _ := br.SessionTelemetry(ctx, orgID, se.SessionKey)
	settings, featureOn, _ := m.svc.Settings(ctx, orgID)
	keys := make([]map[string]any, 0, len(recs))
	for _, r := range recs {
		keys = append(keys, map[string]any{"execution_id": r.ExecutionID, "created_at": r.CreatedAt, "object_key": r.ObjectKey,
			"model": r.ModelRequested, "status": r.Status, "partial": r.Partial})
	}
	manifest := map[string]any{
		"manifest_version": 1, "organization_id": orgID, "session_key": se.SessionKey, "user_id": se.UserID,
		"client": se.ClientName, "first_at": se.FirstAt, "last_at": se.LastAt, "records": keys,
		"tags": se.Tags, "labels": se.Labels, "resolved": se.Resolved, "reward": se.Reward, "label_source": se.LabelSource,
		"telemetry": tel,
		"governance": map[string]any{"consent_basis": "organization opt-in (data_capture)", "feature_enabled": featureOn,
			"capture_mode": settings.Mode, "redaction": map[string]any{"enabled": settings.Redact, "method": "regex", "version": RedactorVersion},
			"retention_days": settings.RetentionDays, "retention_until": se.LastAt.AddDate(0, 0, settings.RetentionDays),
			"image_scrub": "none", "license": nil},
	}
	body, _ := json.MarshalIndent(manifest, "", "  ")
	key := joinKey(store.Prefix(), fmt.Sprintf("org=%d/sessions/%s.manifest.json", orgID, Hash([]byte(se.SessionKey))[:32]))
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := store.Put(c, key, body, "application/json", ""); err != nil {
		return err
	}
	return br.MarkManifest(ctx, orgID, se.SessionKey, key)
}
