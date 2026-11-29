package migrationtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// proxiedStore behaves like an S3-compatible bucket behind Cloudflare: it keeps
// the bytes it was given, remembers the Content-Encoding each Put declared, and
// hands a gzip object back DECODED, as the proxy does for a reader that sends
// Accept-Encoding: identity (the AWS SDK on every GetObject).
type proxiedStore struct {
	*memStore
	mu        sync.Mutex
	encodings map[string]string
}

func newProxiedStore(bucket string) *proxiedStore {
	return &proxiedStore{memStore: newMemStore(bucket), encodings: map[string]string{}}
}

func (p *proxiedStore) Put(ctx context.Context, key string, body []byte, ct, enc string) error {
	p.mu.Lock()
	p.encodings[key] = enc
	p.mu.Unlock()
	return p.memStore.Put(ctx, key, body, ct, enc)
}

func (p *proxiedStore) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := p.memStore.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if capture.IsGzip(b) {
		return gunzipBytes(b)
	}
	return b, nil
}

func gunzipBytes(b []byte) ([]byte, error) {
	return capture.Gunzip(b)
}

// brokenStore accepts writes and refuses every read.
type brokenStore struct{ *memStore }

func (brokenStore) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("read record object: AccessDenied")
}

type storeFactory struct{ store capture.ObjectStore }

func (f storeFactory) Platform() capture.ObjectStore { return f.store }
func (f storeFactory) ForDestination(context.Context, capture.Destination) (capture.ObjectStore, error) {
	return f.store, nil
}

// the schema: objects are stored without Content-Encoding, a record that comes back
// decoded by a proxy still reads, and an export counts the records it could not
// read instead of finishing clean and empty.
func Test000130_CaptureExportSurvivesProxyDecodingAndCountsSkips(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion) // the repository writes the schema's columns
	require.True(t, h.HasColumn(t, "capture_exports", "skipped"))
	_, err := h.DB.Exec(`INSERT INTO users (id, issuer, subject, email, name) VALUES (42, 't', 'u42', 'james@acme.test', 'James')`)
	require.NoError(t, err)

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := capturerepo.New(gdb)
	ctx := context.Background()
	bucket := newProxiedStore("tokamak-capture")
	svc := capture.NewService(capture.Config{Enabled: true}, repo, featuresOn{}, storeFactory{bucket}, plainCipher{}, zerolog.Nop())
	up := capture.NewUploader(svc, zerolog.Nop())

	now := time.Now().UTC().Truncate(time.Second)
	turns := []capture.Event{
		anthropicTurn("cccccccc-0000-4000-8000-000000000001", "sess-C", now.Add(-2*time.Minute), []string{"pick the red cube"}, "Moving to the cube.", "toolu_1"),
		anthropicTurn("cccccccc-0000-4000-8000-000000000002", "sess-C", now.Add(-time.Minute), []string{"pick the red cube",
			`{"role":"assistant","content":[{"type":"text","text":"Moving to the cube."},{"type":"tool_use","id":"toolu_1","name":"move","input":{"x":1}}]}`,
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"arrived"}]}`}, "Grasped.", ""),
	}
	for _, ev := range turns {
		b, err := capture.Build(ev, "captures", "tokamak-capture")
		require.NoError(t, err)
		require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b}))
	}
	for up.Pass(ctx) > 0 {
	}
	require.EqualValues(t, 2, h.QueryInt(t, `SELECT count(*) FROM capture_records`))

	// Every stored object is gzip bytes under a .gz key with NO Content-Encoding.
	bucket.mu.Lock()
	require.NotEmpty(t, bucket.encodings)
	for key, enc := range bucket.encodings {
		require.Empty(t, enc, "object %s must not carry Content-Encoding", key)
	}
	bucket.mu.Unlock()
	for _, key := range bucket.keys("/dt=") {
		stored, err := bucket.memStore.Get(ctx, key) // the raw store, under its own lock, not the decoding proxy
		require.NoError(t, err)
		require.True(t, capture.IsGzip(stored), "record %s is stored gzipped", key)
	}

	// The record view reads through the decoding proxy.
	d, err := svc.Record(ctx, 9, turns[1].ExecutionID, time.Minute)
	require.NoError(t, err)
	body := d.Envelope["request"].(map[string]any)["body"].(map[string]any)
	require.Len(t, body["messages"], 3, "prompt blocks rehydrate through the proxy")

	man := capture.NewManifester(svc, time.Hour, zerolog.Nop())
	folded, _ := man.Pass(ctx)
	require.EqualValues(t, 1, folded)

	// The export reads every record through the proxy and writes the dataset.
	x := capture.NewExporter(svc, time.Hour, zerolog.Nop())
	e, err := svc.CreateExport(ctx, 9, capture.ExportRequest{Format: capture.FormatATIF}, nil)
	require.NoError(t, err)
	require.True(t, x.RunOnce(ctx))
	got, err := svc.ExportWithLinks(ctx, 9, e.ID, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "done", got.State, "%v", got.Error)
	require.Equal(t, 1, got.Sessions)
	require.Equal(t, 2, got.Steps)
	require.Equal(t, 0, got.Skipped)
	require.Empty(t, bucket.encodings[got.ObjectPrefix+"/data/part-00000.jsonl.gz"], "export parts carry no Content-Encoding either")
	raw, err := bucket.memStore.Get(ctx, got.ObjectPrefix+"/data/part-00000.jsonl.gz")
	require.NoError(t, err)
	var tr map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(gunzipAll(t, raw)), &tr))
	require.Len(t, tr["steps"], 4, "system, user, agent (tool result as its observation), agent")
	var manifest map[string]any
	man1, err := bucket.memStore.Get(ctx, got.ObjectPrefix+"/manifest.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(man1, &manifest))
	require.EqualValues(t, 0, manifest["skipped"])

	// A bucket that refuses reads: the export fails with the count, never
	// "done" with an empty dataset.
	broken := capture.NewService(capture.Config{Enabled: true}, repo, featuresOn{}, storeFactory{brokenStore{bucket.memStore}}, plainCipher{}, zerolog.Nop())
	xb := capture.NewExporter(broken, time.Hour, zerolog.Nop())
	e2, err := broken.CreateExport(ctx, 9, capture.ExportRequest{Format: capture.FormatATIF}, nil)
	require.NoError(t, err)
	require.True(t, xb.RunOnce(ctx))
	got2, err := broken.ExportWithLinks(ctx, 9, e2.ID, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "failed", got2.State)
	require.Equal(t, 2, got2.Skipped)
	require.Equal(t, 0, got2.Sessions)
	require.NotNil(t, got2.Error)
	require.Contains(t, *got2.Error, "2 skipped")
	require.Contains(t, *got2.Error, "AccessDenied")
	require.EqualValues(t, 2, h.QueryInt(t, `SELECT skipped FROM capture_exports WHERE id = '`+e2.ID+`'`))
}
