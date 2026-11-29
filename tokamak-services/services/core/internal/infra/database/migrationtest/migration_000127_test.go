package migrationtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/infra/database/repository/capturerepo"
)

// memStore is an in-memory bucket that can be told to fail.
type memStore struct {
	mu      sync.Mutex
	bucket  string
	objects map[string][]byte
	puts    map[string]int
	failPut error
}

func newMemStore(bucket string) *memStore {
	return &memStore{bucket: bucket, objects: map[string][]byte{}, puts: map[string]int{}}
}
func (m *memStore) Put(_ context.Context, key string, body []byte, _, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPut != nil {
		return m.failPut
	}
	m.objects[key] = append([]byte(nil), body...)
	m.puts[key]++
	return nil
}
func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, errors.New("no such key")
	}
	return b, nil
}
func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}
func (m *memStore) Presign(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://example.test/" + key, nil
}
func (m *memStore) Bucket() string { return m.bucket }
func (m *memStore) Prefix() string { return "captures" }

func (m *memStore) keys(prefix string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		if strings.Contains(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

type memFactory struct{ platform, org *memStore }

func (f memFactory) Platform() capture.ObjectStore { return f.platform }
func (f memFactory) ForDestination(context.Context, capture.Destination) (capture.ObjectStore, error) {
	return f.org, nil
}

type featuresOn struct{}

func (featuresOn) FeatureEnabled(context.Context, uint, string) (bool, error) { return true, nil }

type plainCipher struct{}

func (plainCipher) Encrypt(p, aad string) (string, string, error) {
	return "enc:" + aad + ":" + p, "v1", nil
}
func (plainCipher) Decrypt(_, c, aad string) (string, error) {
	return strings.TrimPrefix(c, "enc:"+aad+":"), nil
}

func captureEvent(id string, at time.Time, msgs ...string) capture.Event {
	settings := capture.DefaultSettings(9)
	settings.Mode = capture.ModeFull
	var turns []string
	for _, m := range msgs {
		turns = append(turns, fmt.Sprintf(`{"role":"user","content":%q}`, m))
	}
	req := `{"model":"m","system":"You are a robot controller","tools":[{"name":"move"}],"messages":[` + strings.Join(turns, ",") + `]}`
	return capture.Event{ExecutionID: id, OrganizationID: 9, UserID: "42", Route: "/v1/messages",
		Request: []byte(req), Response: []byte(`{"type":"message","content":[{"type":"text","text":"moving the gripper"}]}`),
		Status: 200, PromptTokens: 10, CompletionTokens: 3, Tags: []string{"exp-42"}, ClientSessionID: "sess-1",
		StartedAt: at.Add(-time.Second), EndedAt: at,
		Decision: capture.Decision{Capture: true, Mode: capture.ModeFull, Settings: settings, Destination: capture.DestinationPlatform}}
}

// the schema adds the capture tables; the pipeline stages a record, uploads it
// with its blocks exactly once, dead-letters a destination that keeps
// failing, and retention removes rows and objects together.
func Test000127_DataCapturePipeline(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion) // the repository writes the schema's member_self_export; 127's tables are asserted below
	for _, table := range []string{"org_capture_settings", "org_capture_destinations", "capture_outbox", "capture_records", "capture_blocks"} {
		require.True(t, h.HasTable(t, table), table)
	}
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := capturerepo.New(gdb)
	ctx := context.Background()
	platform, org := newMemStore("tokamak-capture"), newMemStore("org-capture")
	// AllowPrivateEndpoints: the organization destination below is a local
	// MinIO (http, private), as on the local stack.
	svc := capture.NewService(capture.Config{Enabled: true, MaxAttempts: 2, UploadWorkers: 2, AllowPrivateEndpoints: true}, repo, featuresOn{},
		memFactory{platform: platform, org: org}, plainCipher{}, zerolog.Nop())

	// Settings: defaults until saved; the CHECK refuses an unknown mode.
	st, on, err := svc.Settings(ctx, 9)
	require.NoError(t, err)
	require.True(t, on)
	require.Equal(t, capture.ModeMetadataOnly, st.Mode)
	st.Mode, st.DefaultTags = capture.ModeFull, []string{"org:acme"}
	saved, err := svc.UpdateSettings(ctx, st)
	require.NoError(t, err)
	require.Equal(t, capture.ModeFull, saved.Mode)
	require.Equal(t, []string{"org:acme"}, saved.DefaultTags)
	st.Mode = "bogus"
	_, err = svc.UpdateSettings(ctx, st)
	require.ErrorIs(t, err, capture.ErrInvalid)
	require.Equal(t, capture.ModeFull, svc.Decide(ctx, 9, "", false).Mode)

	// Two turns of one session share the system prompt and tools.
	now := time.Now().UTC().Truncate(time.Second)
	b1, err := capture.Build(captureEvent("11111111-1111-4111-8111-111111111111", now, "pick the cube"), "captures", "tokamak-capture")
	require.NoError(t, err)
	b2, err := capture.Build(captureEvent("22222222-2222-4222-8222-222222222222", now, "pick the cube", "now place it"), "captures", "tokamak-capture")
	require.NoError(t, err)
	require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b1}))
	require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b1}), "re-staging the same execution is a no-op")

	up := capture.NewUploader(svc, zerolog.Nop())
	require.Equal(t, 1, up.Pass(ctx))
	require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b2}))
	require.Equal(t, 1, up.Pass(ctx))
	require.Equal(t, 0, up.Pass(ctx), "outbox drained")
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM capture_outbox`))
	require.EqualValues(t, 2, h.QueryInt(t, `SELECT count(*) FROM capture_records WHERE organization_id = 9`))
	require.EqualValues(t, 2, h.QueryInt(t, `SELECT count(*) FROM capture_records WHERE tags @> ARRAY['exp-42'] AND preview @@ to_tsquery('simple', 'gripper')`))
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM capture_records WHERE preview @@ to_tsquery('simple', 'place')`),
		"the preview is the first user turn and the last assistant text, not the whole history")
	// tools + system + "pick the cube" + "now place it" = 4 distinct blocks, each put once.
	require.EqualValues(t, 4, h.QueryInt(t, `SELECT count(*) FROM capture_blocks WHERE organization_id = 9`))
	blocks := platform.keys("/blocks/")
	require.Len(t, blocks, 4)
	for _, k := range blocks {
		require.Equal(t, 1, platform.puts[k], "a block resent every turn is stored once: %s", k)
	}
	require.Len(t, platform.keys("dt="), 2)

	stats, err := svc.Stats(ctx, 9)
	require.NoError(t, err)
	require.EqualValues(t, 2, stats.Records24h)

	// A destination that keeps refusing puts dead-letters after MaxAttempts,
	// stays visible, and is re-queued by an explicit retry.
	// A coded error, as the S3 SDK returns: last_error keeps only the code.
	platform.failPut = s3CodedError("AccessDenied")
	b3, _ := capture.Build(captureEvent("33333333-3333-4333-8333-333333333333", now, "third"), "captures", "tokamak-capture")
	require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b3}))
	for i := 0; i < 2; i++ {
		up.Pass(ctx)
		_, _ = h.DB.Exec(`UPDATE capture_outbox SET next_attempt_at = now() - interval '1 second'`)
	}
	require.EqualValues(t, 1, h.QueryInt(t, `SELECT count(*) FROM capture_outbox WHERE dead_lettered_at IS NOT NULL`))
	stats, _ = svc.Stats(ctx, 9)
	require.EqualValues(t, 1, stats.DeadLetters)
	require.NotNil(t, stats.LastDeadError)
	require.Contains(t, *stats.LastDeadError, "AccessDenied")
	platform.failPut = nil
	n, err := svc.RetryDeadLetters(ctx, 9)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Equal(t, 1, up.Pass(ctx))
	require.EqualValues(t, 3, h.QueryInt(t, `SELECT count(*) FROM capture_records`))

	// Destinations: the secret is stored as ciphertext and never read back.
	d, err := svc.SetDestination(ctx, capture.Destination{OrganizationID: 9, Bucket: "org-capture", AccessKeyID: "AKIAORGKEY1234567890",
		SecretAccessKey: "s3cr3t", Endpoint: "http://minio:9000", PathStyle: true})
	require.NoError(t, err)
	require.Empty(t, d.SecretAccessKey)
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM org_capture_destinations WHERE secret_ciphertext LIKE '%s3cr3t' AND secret_ciphertext NOT LIKE 'enc:%'`))
	verified, err := svc.VerifyDestination(ctx, 9)
	require.NoError(t, err)
	require.NotNil(t, verified.VerifiedAt)
	// An update that leaves the (masked) key id and the secret empty keeps both.
	kept, err := svc.SetDestination(ctx, capture.Destination{OrganizationID: 9, Bucket: "org-capture", Prefix: "lab"})
	require.NoError(t, err)
	require.Equal(t, "AKIAORGKEY1234567890", kept.AccessKeyID)
	require.NotEmpty(t, kept.SecretCiphertext)
	svc.Invalidate(9)
	require.Equal(t, capture.DestinationOrg, svc.Decide(ctx, 9, "", false).Destination)

	// Retention: an expired row and its object go together.
	_, err = h.DB.Exec(`UPDATE capture_records SET expires_at = now() - interval '1 minute' WHERE execution_id = '11111111-1111-4111-8111-111111111111'`)
	require.NoError(t, err)
	records, _ := capture.NewRetention(svc, time.Hour, zerolog.Nop()).Sweep(ctx, time.Now())
	require.Equal(t, 1, records)
	require.Len(t, platform.keys("11111111-1111-4111-8111-111111111111"), 0)
	require.EqualValues(t, 2, h.QueryInt(t, `SELECT count(*) FROM capture_records`))

	// Purge by range, narrowed to one principal (an agent's backing principal,
	// say): only that principal's rows in the range go.
	_, err = h.DB.Exec(`UPDATE capture_records SET user_id = '77' WHERE execution_id = '33333333-3333-4333-8333-333333333333'`)
	require.NoError(t, err)
	purged, err := svc.Purge(ctx, 9, "77", now.Add(-time.Hour), now.Add(-time.Minute))
	require.NoError(t, err)
	require.Zero(t, purged, "the range still applies")
	purged, err = svc.Purge(ctx, 9, "77", now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, purged)
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM capture_records WHERE user_id = '77'`))
	require.EqualValues(t, 1, h.QueryInt(t, `SELECT count(*) FROM capture_records WHERE user_id = '42'`), "another principal's record stays")
	require.Len(t, platform.keys("33333333-3333-4333-8333-333333333333"), 0, "the purged record's object went with it")

	// Purge by range, everyone.
	purged, err = svc.Purge(ctx, 9, "", now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, purged)
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM capture_records`))

}

// s3CodedError mimics an S3 API error: the uploader classifies failures by
// ErrorCode, never by message text.
type s3CodedError string

func (e s3CodedError) Error() string     { return "api error " + string(e) + ": request refused" }
func (e s3CodedError) ErrorCode() string { return string(e) }
