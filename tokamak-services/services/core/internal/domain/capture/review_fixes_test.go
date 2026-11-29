package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// ── endpoint rules ──────────────────────────────────────────────────────────

func TestValidateEndpoint(t *testing.T) {
	cases := []struct {
		endpoint     string
		allowPrivate bool
		ok           bool
	}{
		{"", false, true},
		{"https://s3.eu-west-1.amazonaws.com", false, true},
		{"https://storage.googleapis.com", false, true},
		{"https://abc123.r2.cloudflarestorage.com/", false, true},
		{"https://8.8.8.8", false, true},
		{"http://s3.amazonaws.com", false, false},
		{"ftp://s3.amazonaws.com", false, false},
		{"s3.amazonaws.com", false, false},
		{"https://user:pw@s3.amazonaws.com", false, false},
		{"https://s3.amazonaws.com?x=1", false, false},
		{"https://127.0.0.1", false, false},
		{"https://127.0.0.1:9000", false, false},
		{"https://[::1]", false, false},
		{"https://10.0.0.5", false, false},
		{"https://172.16.3.4", false, false},
		{"https://192.168.1.1", false, false},
		{"https://169.254.169.254", false, false},
		{"https://[fe80::1]", false, false},
		{"https://[fd00:ec2::254]", false, false},
		{"https://100.64.0.1", false, false},
		{"https://0.0.0.0", false, false},
		{"https://224.0.0.1", false, false},
		{"https://[::ffff:127.0.0.1]", false, false},
		{"https://[64:ff9b::a9fe:a9fe]", false, false},
		{"https://metadata.google.internal", false, false},
		{"https://metadata", false, false},
		{"https://capture-minio:9000", false, false},
		{"https://localhost", false, false},
		{"https://api.localhost", false, false},
		{"https://minio.tokamak.svc.cluster.local", false, false},
		// The local-development flag admits http and private hosts, never
		// userinfo or a non-http scheme.
		{"http://capture-minio:9000", true, true},
		{"http://127.0.0.1:19000", true, true},
		{"https://169.254.169.254", true, false},
		{"http://[fe80::1]:9000", true, false},
		{"http://metadata.google.internal", true, false},
		// Verbatim what the settings form saved when a value was typed into
		// the middle of "http://capture-minio:9000": host "cahttp", empty
		// port and a path. Refused by the no-path/empty-port rule.
		{"http://cahttp://169.254.169.254pture-minio:9000", true, false},
		{"http://capture-minio:9000/169.254.169.254", true, false},
		{"https://s3.example.com/bucket", false, false},
		{"https://s3.example.com:", false, false},
		{"http://user:pw@capture-minio:9000", true, false},
		{"file:///etc/passwd", true, false},
	}
	for _, c := range cases {
		err := ValidateEndpoint(c.endpoint, c.allowPrivate)
		if c.ok {
			require.NoError(t, err, "%q allowPrivate=%v", c.endpoint, c.allowPrivate)
		} else {
			require.ErrorIs(t, err, ErrInvalid, "%q allowPrivate=%v", c.endpoint, c.allowPrivate)
		}
	}
}

func TestBlockedAddr(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "169.254.169.254", "10.1.2.3", "192.168.0.1", "172.31.255.255",
		"100.100.100.200", "0.0.0.0", "::", "::1", "fe80::1", "fc00::1", "ff02::1", "::ffff:10.0.0.1",
		"64:ff9b::7f00:1", "2002:a9fe:a9fe::1", "255.255.255.255"} {
		require.True(t, BlockedAddr(netip.MustParseAddr(a)), a)
	}
	for _, a := range []string{"8.8.8.8", "52.216.1.1", "2600:1f18::1", "64:ff9b::808:808", "2002:808:808::1"} {
		require.False(t, BlockedAddr(netip.MustParseAddr(a)), a)
	}
}

func TestDestinationValidateRejectsIPBucketAndHostileRegion(t *testing.T) {
	d := Destination{Bucket: "169.254.169.254", AccessKeyID: "k", SecretAccessKey: "s"}
	require.ErrorIs(t, d.Validate(true), ErrInvalid)
	d = Destination{Bucket: "org-capture", Region: "x.evil.example/", AccessKeyID: "k", SecretAccessKey: "s"}
	require.ErrorIs(t, d.Validate(true), ErrInvalid)
	d.Region = "eu-west-1"
	require.NoError(t, d.Validate(true))
}

func TestSetDestinationEnforcesEndpointRules(t *testing.T) {
	repo := newReviewRepo()
	svc := NewService(Config{Enabled: true}, repo, nil, nil, reviewCipher{}, zerolog.Nop())
	ctx := context.Background()
	_, err := svc.SetDestination(ctx, Destination{OrganizationID: 5, Bucket: "org-capture", Endpoint: "http://169.254.169.254",
		AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "s"})
	require.ErrorIs(t, err, ErrInvalid)
	_, err = svc.SetDestination(ctx, Destination{OrganizationID: 5, Bucket: "org-capture", Endpoint: "http://capture-minio:9000",
		AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "s"})
	require.ErrorIs(t, err, ErrInvalid, "http and private hosts need the local-development flag")

	dev := NewService(Config{Enabled: true, AllowPrivateEndpoints: true}, repo, nil, nil, reviewCipher{}, zerolog.Nop())
	_, err = dev.SetDestination(ctx, Destination{OrganizationID: 5, Bucket: "org-capture", Endpoint: "http://capture-minio:9000",
		AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "s"})
	require.NoError(t, err)
}

// ── verify probe ────────────────────────────────────────────────────────────

type codedErr struct{ code, msg string }

func (e codedErr) Error() string     { return e.msg }
func (e codedErr) ErrorCode() string { return e.code }

func TestVerifyDestinationErrorsAreGeneric(t *testing.T) {
	repo := newReviewRepo()
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-capture", AccessKeyID: "k", SecretCiphertext: "s", KeyID: "v1"}
	store := newReviewStore()
	store.putErr = fmt.Errorf("operation error S3: PutObject, https response error: dial tcp 10.0.0.7:9000 internal-db.corp body=<secret>: %w",
		codedErr{code: "AccessDenied", msg: "Access Denied"})
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{org: store}, reviewCipher{}, zerolog.Nop())

	d, err := svc.VerifyDestination(context.Background(), 5)
	var pe *ProbeError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "put", pe.Stage)
	require.Equal(t, "AccessDenied", pe.Code)
	for _, leak := range []string{"10.0.0.7", "internal-db", "secret", "dial"} {
		require.NotContains(t, err.Error(), leak)
		require.NotNil(t, d.LastError)
		require.NotContains(t, *d.LastError, leak, "the stored last_error is shown to the organization")
	}

	store.putErr = fmt.Errorf("dial tcp 169.254.169.254:443: %w", ErrEndpointBlocked)
	_, err = svc.VerifyDestination(context.Background(), 5)
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "endpoint_blocked", pe.Code)
	require.NotContains(t, err.Error(), "169.254")

	store.putErr = codedErr{code: "evil code with <html> and spaces", msg: "x"}
	_, err = svc.VerifyDestination(context.Background(), 5)
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "network", pe.Code, "a code that is not a short token is not echoed")
}

// ── redaction ───────────────────────────────────────────────────────────────

func TestRedactValueSkipsOnlyThinkingSignatures(t *testing.T) {
	key := "AKIAABCDEFGHIJKLMNOP"
	toolUse := map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{"signature": key, "data": key}}
	_, n := RedactValue(toolUse)
	require.Equal(t, 2, n)
	input := toolUse["input"].(map[string]any)
	require.Equal(t, "[REDACTED:aws_access_key]", input["signature"], "a signature field outside a thinking block is redacted")
	require.Equal(t, "[REDACTED:aws_access_key]", input["data"])

	thinking := map[string]any{"type": "thinking", "thinking": "k " + key, "signature": key}
	_, n = RedactValue(thinking)
	require.Equal(t, 1, n)
	require.Equal(t, key, thinking["signature"], "thinking signatures round-trip")

	redacted := map[string]any{"type": "redacted_thinking", "data": key, "signature": key}
	_, n = RedactValue(redacted)
	require.Equal(t, 1, n, "only data is opaque on redacted_thinking")
	require.Equal(t, key, redacted["data"])
}

func TestRequestHashIsOverTheRedactedBody(t *testing.T) {
	ev := fullEvent()
	b, err := Build(ev, "", "bucket")
	require.NoError(t, err)
	raw, err := Gunzip(b.Payload)
	require.NoError(t, err)
	var env map[string]any
	require.NoError(t, json.Unmarshal(raw, &env))
	sum := env["request"].(map[string]any)["sha256"]
	require.NotEqual(t, Hash(ev.Request), sum, "a raw-body digest would confirm a guessed secret")
	redacted, _ := RedactString(string(ev.Request))
	require.Equal(t, Hash([]byte(redacted)), sum)

	ev.Decision.Settings.Redact = false
	b, err = Build(ev, "", "bucket")
	require.NoError(t, err)
	raw, _ = Gunzip(b.Payload)
	require.NoError(t, json.Unmarshal(raw, &env))
	require.Equal(t, Hash(ev.Request), env["request"].(map[string]any)["sha256"], "no redaction: the body as sent")
}

// ── writer: destination lookups ─────────────────────────────────────────────

func orgEvent(id string) Event {
	ev := fullEvent()
	ev.ExecutionID = id
	ev.OrganizationID = 5
	ev.Decision.Destination = DestinationOrg
	return ev
}

func TestBuildCachesOrgDestination(t *testing.T) {
	repo := newReviewRepo()
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-capture", Prefix: "lab"}
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{org: newReviewStore()}, nil, zerolog.Nop())
	for i := 0; i < 5; i++ {
		b, err := svc.build(orgEvent(fmt.Sprintf("e-%d", i)))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(b.ObjectKey, "lab/org=5/"), b.ObjectKey)
		require.Equal(t, "org-capture", b.Index.Bucket)
	}
	require.EqualValues(t, 1, repo.destLookups.Load(), "one lookup per TTL, not per event")

	svc.Invalidate(5)
	repo.mu.Lock()
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-capture", Prefix: "moved"}
	repo.mu.Unlock()
	b, err := svc.build(orgEvent("e-after"))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(b.ObjectKey, "moved/"), "Invalidate drops the cached destination")
}

func TestBuildDropsWhenOrgDestinationUnavailable(t *testing.T) {
	repo := newReviewRepo()
	repo.destErr = errors.New("capture pool exhausted")
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{org: newReviewStore()}, nil, zerolog.Nop())
	_, err := svc.build(orgEvent("e-1"))
	require.Error(t, err, "never a key without the organization's prefix")
	_, err = svc.build(orgEvent("e-2"))
	require.Error(t, err)
	require.EqualValues(t, 2, svc.metrics.DroppedDestination.Load())
	require.EqualValues(t, 1, repo.destLookups.Load(), "a failed lookup is cached briefly so the writer is not stalled")

	svc.writeBatch([]Event{orgEvent("e-3")})
	require.EqualValues(t, 1, svc.metrics.DroppedBuild.Load(), "the writer counts the drop")
	require.Empty(t, repo.inserted)
}

// ── writer: shutdown ────────────────────────────────────────────────────────

func TestStopIsIdempotent(t *testing.T) {
	svc := NewService(Config{Enabled: true}, newReviewRepo(), nil, nil, nil, zerolog.Nop())
	svc.Start()
	svc.Stop()
	require.NotPanics(t, svc.Stop)
	never := NewService(Config{Enabled: true}, newReviewRepo(), nil, nil, nil, zerolog.Nop())
	require.NotPanics(t, never.Stop, "Stop before Start")
}

func TestStopDrainsEventsThatArriveDuringShutdown(t *testing.T) {
	repo := newReviewRepo()
	svc := NewService(Config{Enabled: true, FlushInterval: time.Hour}, repo, nil, nil, nil, zerolog.Nop())
	svc.drainIdle = 150 * time.Millisecond
	svc.Start()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// In-flight requests finishing after Stop was called: each gap is
		// shorter than the idle grace, so the drain must keep reading.
		for i := 0; i < 5; i++ {
			time.Sleep(50 * time.Millisecond)
			ev := fullEvent()
			ev.ExecutionID = fmt.Sprintf("late-%d", i)
			require.True(t, svc.Enqueue(ev))
		}
	}()
	time.Sleep(10 * time.Millisecond)
	svc.Stop()
	wg.Wait()
	require.Len(t, repo.insertedIDs(), 5, "the old drain returned the first time the queue was momentarily empty")
}

func TestStopDrainHonoursDeadline(t *testing.T) {
	repo := newReviewRepo()
	svc := NewService(Config{Enabled: true, FlushInterval: time.Hour}, repo, nil, nil, nil, zerolog.Nop())
	svc.drainIdle = time.Second
	svc.drainDeadline = 100 * time.Millisecond
	svc.Start()
	started := time.Now()
	svc.Stop()
	require.Less(t, time.Since(started), 900*time.Millisecond, "the deadline bounds the drain")
}

// ── retention and purge ─────────────────────────────────────────────────────

func seedRecords(repo *reviewRepo, store *reviewStore, n int, created time.Time, expires time.Time) {
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("rec-%03d", i)
		key := "captures/org=5/" + id + ".json.gz"
		repo.records[id] = IndexRow{ExecutionID: id, OrganizationID: 5, StorageProvider: DestinationPlatform, ObjectKey: key,
			CreatedAt: created.Add(time.Duration(i) * time.Second), ExpiresAt: expires.Add(time.Duration(i) * time.Second)}
		store.objects[key] = true
	}
}

func TestPurgeKeepsRowsWhoseObjectsFailed(t *testing.T) {
	repo := newReviewRepo()
	store := newReviewStore()
	now := time.Now().UTC()
	seedRecords(repo, store, 450, now.Add(-time.Hour), now.Add(time.Hour))
	store.failDelete["captures/org=5/rec-007.json.gz"] = true
	store.failDelete["captures/org=5/rec-321.json.gz"] = true
	delete(store.objects, "captures/org=5/rec-100.json.gz") // already absent
	store.notFound["captures/org=5/rec-100.json.gz"] = true
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{platform: store}, nil, zerolog.Nop())

	n, err := svc.Purge(context.Background(), 5, "", now.Add(-2*time.Hour), now)
	var partial *PurgeIncompleteError
	require.ErrorAs(t, err, &partial)
	require.Equal(t, 448, n, "NotFound counts as deleted; failures do not")
	require.Equal(t, 448, partial.Purged)
	require.Equal(t, 2, partial.Failed)
	require.ElementsMatch(t, []string{"rec-007", "rec-321"}, repo.recordIDs(), "rows kept for a retry")

	// Repeating the purge retries exactly those.
	store.failDelete = map[string]bool{}
	n, err = svc.Purge(context.Background(), 5, "", now.Add(-2*time.Hour), now)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Empty(t, repo.recordIDs())
	require.Empty(t, store.objects)
}

func TestRetentionKeepsRowsWhoseObjectsFailed(t *testing.T) {
	repo := newReviewRepo()
	store := newReviewStore()
	now := time.Now().UTC()
	seedRecords(repo, store, 250, now.Add(-100*24*time.Hour), now.Add(-time.Hour))
	for i := 0; i < 250; i += 50 {
		store.failDelete[fmt.Sprintf("captures/org=5/rec-%03d.json.gz", i)] = true
	}
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{platform: store}, nil, zerolog.Nop())
	ret := NewRetention(svc, time.Hour, zerolog.Nop())
	records, _ := ret.Sweep(context.Background(), now)
	require.Equal(t, 245, records, "an undeletable object does not hold back the rest of its batch")
	require.ElementsMatch(t, []string{"rec-000", "rec-050", "rec-100", "rec-150", "rec-200"}, repo.recordIDs(),
		"rows whose object delete failed stay for the next sweep")
	require.Positive(t, svc.metrics.RetentionFailures.Load())

	store.failDelete = map[string]bool{}
	records, _ = ret.Sweep(context.Background(), now)
	require.Equal(t, 5, records, "the next sweep retries them")
	require.Empty(t, repo.recordIDs())
}

func TestRetentionGivesUpOnAFailingStoreForTheBatch(t *testing.T) {
	repo := newReviewRepo()
	store := newReviewStore()
	now := time.Now().UTC()
	seedRecords(repo, store, 20, now.Add(-100*24*time.Hour), now.Add(-time.Hour))
	for k := range store.objects {
		store.failDelete[k] = true
	}
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{platform: store}, nil, zerolog.Nop())
	records, _ := NewRetention(svc, time.Hour, zerolog.Nop()).Sweep(context.Background(), now)
	require.Zero(t, records)
	require.Len(t, repo.recordIDs(), 20)
	require.EqualValues(t, maxConsecutiveDeleteFailures, store.deleteCalls.Load(), "an unreachable bucket costs a few attempts per batch")
}

func TestRetentionStoreFailureKeepsRows(t *testing.T) {
	repo := newReviewRepo()
	store := newReviewStore()
	now := time.Now().UTC()
	seedRecords(repo, store, 3, now.Add(-100*24*time.Hour), now.Add(-time.Hour))
	svc := NewService(Config{Enabled: true}, repo, nil, reviewFactory{}, nil, zerolog.Nop()) // no platform bucket
	records, _ := NewRetention(svc, time.Hour, zerolog.Nop()).Sweep(context.Background(), now)
	require.Zero(t, records)
	require.Len(t, repo.recordIDs(), 3)
}

// ── fakes ───────────────────────────────────────────────────────────────────

type reviewRepo struct {
	Repository
	mu          sync.Mutex
	dest        map[uint]Destination
	destErr     error
	destDelay   time.Duration
	destLookups atomic.Int64
	records     map[string]IndexRow
	inserted    []Built
}

func newReviewRepo() *reviewRepo {
	return &reviewRepo{dest: map[uint]Destination{}, records: map[string]IndexRow{}}
}

func (r *reviewRepo) GetDestination(_ context.Context, orgID uint) (Destination, error) {
	r.destLookups.Add(1)
	r.mu.Lock()
	err := r.destErr
	d, ok := r.dest[orgID]
	r.mu.Unlock()
	time.Sleep(r.destDelay) // the read happened; a slow answer may be stale
	if err != nil {
		return Destination{}, err
	}
	if !ok {
		return Destination{}, ErrNotFound
	}
	return d, nil
}

func (r *reviewRepo) UpsertDestination(_ context.Context, d Destination) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dest[d.OrganizationID] = d
	return nil
}

func (r *reviewRepo) MarkDestinationVerified(_ context.Context, orgID uint, at time.Time, lastErr *string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.dest[orgID]
	if !at.IsZero() {
		d.VerifiedAt = &at
	}
	d.LastError = lastErr
	r.dest[orgID] = d
	return nil
}

func (r *reviewRepo) InsertOutbox(_ context.Context, rows []Built) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inserted = append(r.inserted, rows...)
	return nil
}

func (r *reviewRepo) insertedIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.inserted))
	for _, b := range r.inserted {
		out = append(out, b.ExecutionID)
	}
	return out
}

func (r *reviewRepo) OutboxBytes(context.Context) (int64, error)       { return 0, nil }
func (r *reviewRepo) AddDropped(context.Context, map[uint]int64) error { return nil }

func (r *reviewRepo) sorted(match func(IndexRow) bool, at func(IndexRow) time.Time, after RecordCursor, limit int) []IndexRow {
	r.mu.Lock()
	defer r.mu.Unlock()
	var rows []IndexRow
	for _, row := range r.records {
		if !match(row) {
			continue
		}
		t := at(row)
		if t.Before(after.At) || (t.Equal(after.At) && row.ExecutionID <= after.ID) {
			continue
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !at(rows[i]).Equal(at(rows[j])) {
			return at(rows[i]).Before(at(rows[j]))
		}
		return rows[i].ExecutionID < rows[j].ExecutionID
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

func (r *reviewRepo) Expired(_ context.Context, now time.Time, after RecordCursor, limit int) ([]IndexRow, error) {
	return r.sorted(func(row IndexRow) bool { return !row.ExpiresAt.After(now) },
		func(row IndexRow) time.Time { return row.ExpiresAt }, after, limit), nil
}

func (r *reviewRepo) RecordsInRange(_ context.Context, orgID uint, userID string, from, to time.Time, after RecordCursor, limit int) ([]IndexRow, error) {
	return r.sorted(func(row IndexRow) bool {
		return row.OrganizationID == orgID && (userID == "" || row.UserID == userID) &&
			!row.CreatedAt.Before(from) && row.CreatedAt.Before(to)
	}, func(row IndexRow) time.Time { return row.CreatedAt }, after, limit), nil
}

func (r *reviewRepo) DeleteRecords(_ context.Context, ids []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		delete(r.records, id)
	}
	return nil
}

func (r *reviewRepo) recordIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.records))
	for id := range r.records {
		out = append(out, id)
	}
	return out
}

func (r *reviewRepo) StaleBlocks(context.Context, time.Time, StaleBlock, int) ([]StaleBlock, error) {
	return nil, nil
}

type reviewStore struct {
	mu          sync.Mutex
	objects     map[string]bool
	failDelete  map[string]bool
	notFound    map[string]bool
	putErr      error
	deleteCalls atomic.Int64
}

func newReviewStore() *reviewStore {
	return &reviewStore{objects: map[string]bool{}, failDelete: map[string]bool{}, notFound: map[string]bool{}}
}

func (s *reviewStore) Put(_ context.Context, key string, _ []byte, _, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.putErr != nil {
		return s.putErr
	}
	s.objects[key] = true
	return nil
}

func (s *reviewStore) Get(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.objects[key] {
		return nil, ErrNotFound
	}
	return []byte("x"), nil
}

func (s *reviewStore) Delete(_ context.Context, key string) error {
	s.deleteCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failDelete[key] {
		return errors.New("503 SlowDown")
	}
	if s.notFound[key] {
		return fmt.Errorf("%w: NoSuchKey", ErrNotFound)
	}
	delete(s.objects, key)
	return nil
}

func (s *reviewStore) Presign(context.Context, string, time.Duration) (string, error) { return "", nil }
func (s *reviewStore) Bucket() string                                                 { return "bucket" }
func (s *reviewStore) Prefix() string                                                 { return "captures" }

type reviewFactory struct{ platform, org *reviewStore }

func (f reviewFactory) Platform() ObjectStore {
	if f.platform == nil {
		return nil
	}
	return f.platform
}

func (f reviewFactory) ForDestination(context.Context, Destination) (ObjectStore, error) {
	if f.org == nil {
		return nil, errors.New("no org store")
	}
	return f.org, nil
}

type reviewCipher struct{}

func (reviewCipher) Encrypt(p, _ string) (string, string, error) { return p, "v1", nil }
func (reviewCipher) Decrypt(_, c, _ string) (string, error)      { return c, nil }

type failRecorder struct {
	Repository
	lastError string
}

func (r *failRecorder) FailOutbox(_ context.Context, _ int64, _ int, _ time.Time, lastError string, _ bool) error {
	r.lastError = lastError
	return nil
}

func TestUploadFailureStoresOnlyACode(t *testing.T) {
	repo := &failRecorder{}
	svc := NewService(Config{Enabled: true, MaxAttempts: 1}, repo, nil, nil, nil, zerolog.Nop())
	leak := "dial tcp 10.0.0.7:9000: connection refused by internal-billing.svc"
	NewUploader(svc, zerolog.Nop()).fail(context.Background(), OutboxRow{ID: 1}, errors.New(leak), true)
	require.Equal(t, "upload failed (network)", repo.lastError)
	require.NotContains(t, repo.lastError, "10.0.0.7", "last_error is shown to the organization")
}

func TestDrainDeadlineDropsCountSeparately(t *testing.T) {
	svc := NewService(Config{Enabled: true, QueueSize: 4}, newReviewRepo(), nil, nil, nil, zerolog.Nop())
	svc.ch <- Event{OrganizationID: 5}
	svc.ch <- Event{OrganizationID: 5}
	svc.dropQueued()
	require.EqualValues(t, 2, svc.metrics.DroppedShutdown.Load())
	require.Zero(t, svc.metrics.DroppedFull.Load(), "a drain deadline is not a full queue")
	require.EqualValues(t, 2, svc.drops[5], "the organization still sees both drops")
}

// previewRepo is both a Repository and a BrowseRepository answering the
// preview aggregate only.
type previewRepo struct {
	Repository
	BrowseRepository
}

func (previewRepo) PreviewExport(context.Context, uint, ExportRequest) (ExportPreview, error) {
	return ExportPreview{Sessions: 3, Steps: 7}, nil
}

func TestPreviewIsAnUpperBoundWithBodyFilters(t *testing.T) {
	svc := NewService(Config{Enabled: true}, previewRepo{}, nil, nil, nil, zerolog.Nop())
	day := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		f     ExportFilters
		upper bool
	}{
		{ExportFilters{}, false},
		{ExportFilters{MaxTurns: 50, ResolvedOnly: true}, false},
		{ExportFilters{MaxTokens: 900}, true},
		{ExportFilters{DropLimitExits: true}, true},
		{ExportFilters{OnePerTask: true}, true},
	} {
		p, err := svc.PreviewExport(context.Background(), 5, ExportRequest{From: day, To: day.Add(24 * time.Hour), Format: "trl", Filters: c.f})
		require.NoError(t, err)
		require.Equal(t, c.upper, p.UpperBound, "%+v", c.f)
		require.EqualValues(t, 7*approxStepBytes, p.ApproxBytes)
	}
}

// ── a transient destination error never reroutes to the platform bucket ────

type featuresOn struct{}

func (featuresOn) FeatureEnabled(context.Context, uint, string) (bool, error) { return true, nil }

type policyRepo struct {
	*reviewRepo
}

func (policyRepo) GetSettings(ctx context.Context, orgID uint) (Settings, error) {
	if err := ctx.Err(); err != nil {
		return Settings{}, err // as a real query would on a cancelled request
	}
	st := DefaultSettings(orgID)
	st.Mode = ModeFull
	return st, nil
}

func TestDecideNeverRoutesToPlatformOnDestinationError(t *testing.T) {
	repo := newReviewRepo()
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-bucket", Prefix: "lab"}
	repo.destErr = errors.New("capture pool exhausted")
	svc := NewService(Config{Enabled: true, PolicyTTL: time.Hour}, policyRepo{repo}, featuresOn{}, nil, nil, zerolog.Nop())

	require.False(t, svc.Decide(context.Background(), 5, "", false).Capture, "an unresolved destination does not capture")
	lookups := repo.destLookups.Load()
	require.False(t, svc.Decide(context.Background(), 5, "", false).Capture)
	require.Equal(t, lookups, repo.destLookups.Load(), "the failure is held briefly, not retried per request")
	require.EqualValues(t, 1, svc.metrics.PolicyFailures.Load())

	repo.destErr = nil
	svc.Invalidate(5)
	d := svc.Decide(context.Background(), 5, "", false)
	require.True(t, d.Capture)
	require.Equal(t, DestinationOrg, d.Destination)

	delete(repo.dest, 5)
	svc.Invalidate(5)
	require.Equal(t, DestinationPlatform, svc.Decide(context.Background(), 5, "", false).Destination, "only a missing row means platform")
}

type exportRepo struct {
	*reviewRepo
	BrowseRepository
	created []Export
}

func (r *exportRepo) CreateExport(_ context.Context, e Export) error {
	r.created = append(r.created, e)
	return nil
}

func TestCreateExportFailsOnDestinationError(t *testing.T) {
	repo := &exportRepo{reviewRepo: newReviewRepo()}
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-bucket"}
	repo.destErr = errors.New("connection reset")
	svc := NewService(Config{Enabled: true}, repo, nil, nil, nil, zerolog.Nop())
	day := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	req := ExportRequest{From: day, To: day.Add(24 * time.Hour), Format: "trl"}

	_, err := svc.CreateExport(context.Background(), 5, req, nil)
	require.Error(t, err)
	require.Empty(t, repo.created, "nothing is queued for the platform bucket")

	repo.destErr = nil
	e, err := svc.CreateExport(context.Background(), 5, req, nil)
	require.NoError(t, err)
	require.Equal(t, DestinationOrg, e.StorageProvider)
}

func TestCancelledCallerDoesNotFailTheOrgPolicy(t *testing.T) {
	repo := newReviewRepo()
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-bucket"}
	svc := NewService(Config{Enabled: true, PolicyTTL: time.Hour}, policyRepo{repo}, featuresOn{}, nil, nil, zerolog.Nop())
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	_ = svc.Decide(gone, 5, "", false) // this caller may give up; the load is detached
	d := svc.Decide(context.Background(), 5, "", false)
	require.True(t, d.Capture, "a disconnected client does not switch capture off for its organization")
	require.Equal(t, DestinationOrg, d.Destination)
	require.Zero(t, svc.metrics.PolicyFailures.Load())
}

func TestConcurrentMissesShareOnePolicyLoad(t *testing.T) {
	repo := newReviewRepo()
	repo.destErr = errors.New("capture pool exhausted")
	repo.destDelay = 100 * time.Millisecond
	svc := NewService(Config{Enabled: true, PolicyTTL: time.Hour}, policyRepo{repo}, featuresOn{}, nil, nil, zerolog.Nop())
	var wg sync.WaitGroup
	var captured atomic.Int64
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if svc.Decide(context.Background(), 5, "", false).Capture {
				captured.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Zero(t, captured.Load())
	require.EqualValues(t, 1, repo.destLookups.Load(), "one load for twenty concurrent misses")
	require.EqualValues(t, 1, svc.metrics.PolicyFailures.Load())
}

func TestInvalidateDuringALoadIsNotOverwrittenByIt(t *testing.T) {
	repo := newReviewRepo()
	repo.dest[5] = Destination{OrganizationID: 5, Bucket: "org-bucket"}
	repo.destDelay = 150 * time.Millisecond
	svc := NewService(Config{Enabled: true, PolicyTTL: time.Hour}, policyRepo{repo}, featuresOn{}, nil, nil, zerolog.Nop())

	stale := make(chan Decision)
	go func() { stale <- svc.Decide(context.Background(), 5, "", false) }()
	time.Sleep(50 * time.Millisecond) // the first load has read the org bucket

	repo.mu.Lock()
	delete(repo.dest, 5) // the admin removes the destination...
	repo.mu.Unlock()
	svc.Invalidate(5) // ...and the write invalidates

	require.Equal(t, DestinationPlatform, svc.Decide(context.Background(), 5, "", false).Destination,
		"a request after Invalidate does not join the load that predates it")
	require.Equal(t, DestinationOrg, (<-stale).Destination)
	require.Equal(t, DestinationPlatform, svc.Decide(context.Background(), 5, "", false).Destination,
		"the stale load did not overwrite the cache when it finished")
}

type panickyFeatures struct{}

func (panickyFeatures) FeatureEnabled(context.Context, uint, string) (bool, error) {
	panic("feature store bug")
}

func TestPolicyLoadPanicIsAFailureNotACrash(t *testing.T) {
	svc := NewService(Config{Enabled: true, PolicyTTL: time.Hour}, policyRepo{newReviewRepo()}, panickyFeatures{}, nil, nil, zerolog.Nop())
	require.False(t, svc.Decide(context.Background(), 5, "", false).Capture)
	require.EqualValues(t, 1, svc.metrics.PolicyFailures.Load())
	require.False(t, svc.Decide(context.Background(), 5, "", false).Capture, "held as a failure, not reloaded")
	require.EqualValues(t, 1, svc.metrics.PolicyFailures.Load())
}
