package captureadmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/capture"
)

// localLikeStore is a store that cannot presign, as local disk.
type localLikeStore struct{ objects map[string][]byte }

func (s *localLikeStore) Put(_ context.Context, k string, b []byte, _, _ string) error {
	s.objects[k] = b
	return nil
}
func (s *localLikeStore) Get(_ context.Context, k string) ([]byte, error) {
	b, ok := s.objects[k]
	if !ok {
		return nil, capture.ErrNotFound
	}
	return b, nil
}
func (s *localLikeStore) Delete(context.Context, string) error { return nil }
func (s *localLikeStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "", capture.ErrPresignUnsupported
}
func (s *localLikeStore) Bucket() string { return "local" }
func (s *localLikeStore) Prefix() string { return "captures" }

type localLikeFactory struct{ store *localLikeStore }

func (f localLikeFactory) Platform() capture.ObjectStore { return f.store }
func (f localLikeFactory) ForDestination(context.Context, capture.Destination) (capture.ObjectStore, error) {
	return f.store, nil
}

// downloadRepo holds exports and records per organization.
type downloadRepo struct {
	capture.Repository
	capture.BrowseRepository
	exports map[uint]map[string]capture.Export
	records map[uint]map[string]capture.Row
	members map[uint]bool
}

func (r *downloadRepo) Export(_ context.Context, orgID uint, id string) (capture.Export, error) {
	e, ok := r.exports[orgID][id]
	if !ok {
		return capture.Export{}, capture.ErrNotFound
	}
	return e, nil
}

func (r *downloadRepo) Record(_ context.Context, orgID uint, id string) (capture.Row, error) {
	row, ok := r.records[orgID][id]
	if !ok {
		return capture.Row{}, capture.ErrNotFound
	}
	return row, nil
}

func (r *downloadRepo) IsMember(_ context.Context, _ uint, userID uint) (bool, error) {
	return r.members[userID], nil
}

func downloadFixture(t *testing.T) *Handler {
	t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"request":{}}`))
	require.NoError(t, zw.Close())
	store := &localLikeStore{objects: map[string][]byte{
		"captures/org=1/exports/cex_a/data/part-00000.jsonl.gz": []byte("part"),
		"captures/org=1/exports/cex_a/manifest.json":            []byte(`{"m":1}`),
		"captures/org=1/exports/cex_s/manifest.json":            []byte(`{"self":1}`),
		"captures/org=1/rec.json.gz":                            gz.Bytes(),
	}}
	files := []capture.ExportFile{
		{Name: "data/part-00000.jsonl.gz", Key: "captures/org=1/exports/cex_a/data/part-00000.jsonl.gz", Bytes: 4},
		{Name: "manifest.json", Key: "captures/org=1/exports/cex_a/manifest.json", Bytes: 7},
	}
	repo := &downloadRepo{
		exports: map[uint]map[string]capture.Export{1: {
			"cex_a": {ID: "cex_a", OrganizationID: 1, State: "done", Scope: capture.ExportScopeOrg, StorageProvider: "platform", Files: files},
			"cex_q": {ID: "cex_q", OrganizationID: 1, State: "running", Scope: capture.ExportScopeOrg, StorageProvider: "platform", Files: files},
			"cex_s": {ID: "cex_s", OrganizationID: 1, State: "done", Scope: capture.ExportScopeSelf, SubjectUserID: "42", StorageProvider: "platform",
				Files: []capture.ExportFile{{Name: "manifest.json", Key: "captures/org=1/exports/cex_s/manifest.json"}}},
		}},
		records: map[uint]map[string]capture.Row{1: {"exec_1": {ExecutionID: "exec_1", StorageProvider: "platform", ObjectKey: "captures/org=1/rec.json.gz"}}},
		members: map[uint]bool{42: true, 43: true},
	}
	return NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, localLikeFactory{store}, nil, zerolog.Nop()), nil, nil)
}

func get(h gin.HandlerFunc, p contract.Principal, params gin.Params) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Params = params
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: p})
	h(c)
	return w
}

func fileParams(exportID, name string) gin.Params {
	return gin.Params{{Key: "exportId", Value: exportID}, {Key: "fileName", Value: "/" + name}}
}

var admin1 = contract.Principal{ID: 1, OrgID: 1, Type: contract.PrincipalUser}

func TestExportFileServesOnlyListedNames(t *testing.T) {
	h := downloadFixture(t)

	w := get(h.ExportFile, admin1, fileParams("cex_a", "data/part-00000.jsonl.gz"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "part", w.Body.String())
	require.Equal(t, "application/gzip", w.Header().Get("Content-Type"))
	require.Equal(t, `attachment; filename=part-00000.jsonl.gz`, w.Header().Get("Content-Disposition"))
	require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))

	for _, name := range []string{"nope.json", "../manifest.json", "data/../manifest.json", "manifest.json\r\nX: y"} {
		w = get(h.ExportFile, admin1, fileParams("cex_a", name))
		require.Equal(t, http.StatusNotFound, w.Code, name)
	}
	// Not finished: no files yet.
	require.Equal(t, http.StatusNotFound, get(h.ExportFile, admin1, fileParams("cex_q", "manifest.json")).Code)
	// Another organization's export is not found from org 2.
	require.Equal(t, http.StatusNotFound, get(h.ExportFile, contract.Principal{ID: 1, OrgID: 2, Type: contract.PrincipalUser},
		fileParams("cex_a", "manifest.json")).Code)
}

func TestExportLinksPointAtServedRoutesWhenPresignUnsupported(t *testing.T) {
	h := downloadFixture(t)
	w := get(h.Export, admin1, gin.Params{{Key: "exportId", Value: "cex_a"}})
	require.Equal(t, http.StatusOK, w.Code)
	var out struct {
		Data struct {
			Files []struct{ Name, URL string } `json:"files"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Equal(t, "v1/admin/active-org/captures/exports/cex_a/files/data/part-00000.jsonl.gz", out.Data.Files[0].URL)
	require.Equal(t, "v1/admin/active-org/captures/exports/cex_a/files/manifest.json", out.Data.Files[1].URL)

	w = get(h.SelfExport, contract.Principal{ID: 42, OrgID: 1, Type: contract.PrincipalUser}, gin.Params{{Key: "exportId", Value: "cex_s"}})
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"url":"v1/me/captures/exports/cex_s/files/manifest.json"`)
}

func TestSelfExportFileIsTheCallersOwnOnly(t *testing.T) {
	h := downloadFixture(t)
	owner := contract.Principal{ID: 42, OrgID: 1, Type: contract.PrincipalUser}
	w := get(h.SelfExportFile, owner, fileParams("cex_s", "manifest.json"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"self":1}`, w.Body.String())

	// Another member, and an administrator's org export, are not found.
	require.Equal(t, http.StatusNotFound, get(h.SelfExportFile, contract.Principal{ID: 43, OrgID: 1, Type: contract.PrincipalUser},
		fileParams("cex_s", "manifest.json")).Code)
	require.Equal(t, http.StatusNotFound, get(h.SelfExportFile, owner, fileParams("cex_a", "manifest.json")).Code)
	// A non-member is refused.
	require.Equal(t, http.StatusForbidden, get(h.SelfExportFile, contract.Principal{ID: 44, OrgID: 1, Type: contract.PrincipalUser},
		fileParams("cex_s", "manifest.json")).Code)
}

func TestRecordRawServedDecompressed(t *testing.T) {
	h := downloadFixture(t)
	w := get(h.RecordRaw, admin1, gin.Params{{Key: "executionId", Value: "exec_1"}})
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"request":{}}`, w.Body.String())
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	require.Equal(t, http.StatusNotFound, get(h.RecordRaw, contract.Principal{ID: 1, OrgID: 2, Type: contract.PrincipalUser},
		gin.Params{{Key: "executionId", Value: "exec_1"}}).Code)
}

// presignStore can presign (an S3 bucket): its files are never served by core.
type presignStore struct{ *localLikeStore }

func (presignStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "https://bucket.example/signed", nil
}

type presignFactory struct{ store presignStore }

func (f presignFactory) Platform() capture.ObjectStore { return f.store }
func (f presignFactory) ForDestination(context.Context, capture.Destination) (capture.ObjectStore, error) {
	return f.store, nil
}

func TestServedRoutesRefuseAPresigningStore(t *testing.T) {
	base := downloadFixture(t)
	repo := base.svc.Repo().(*downloadRepo)
	store := presignStore{&localLikeStore{objects: map[string][]byte{
		"captures/org=1/exports/cex_a/manifest.json": []byte(`{"m":1}`),
		"captures/org=1/exports/cex_s/manifest.json": []byte(`{"self":1}`),
		"captures/org=1/rec.json.gz":                 []byte("x"),
	}}}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, presignFactory{store}, nil, zerolog.Nop()), nil, nil)

	require.Equal(t, http.StatusNotFound, get(h.ExportFile, admin1, fileParams("cex_a", "manifest.json")).Code)
	require.Equal(t, http.StatusNotFound, get(h.SelfExportFile, contract.Principal{ID: 42, OrgID: 1, Type: contract.PrincipalUser},
		fileParams("cex_s", "manifest.json")).Code)
	require.Equal(t, http.StatusNotFound, get(h.RecordRaw, admin1, gin.Params{{Key: "executionId", Value: "exec_1"}}).Code)
}

// openerStore streams through capture.ObjectOpener; Get must not be used.
type openerStore struct{ *localLikeStore }

func (openerStore) Get(context.Context, string) ([]byte, error) {
	panic("served downloads must stream through Open")
}
func (s openerStore) Open(_ context.Context, k string) (io.ReadCloser, int64, error) {
	b, ok := s.objects[k]
	if !ok {
		return nil, 0, capture.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

type openerFactory struct{ store openerStore }

func (f openerFactory) Platform() capture.ObjectStore { return f.store }
func (f openerFactory) ForDestination(context.Context, capture.Destination) (capture.ObjectStore, error) {
	return f.store, nil
}

func TestServedDownloadsStreamThroughOpener(t *testing.T) {
	base := downloadFixture(t)
	repo := base.svc.Repo().(*downloadRepo)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"request":{}}`))
	require.NoError(t, zw.Close())
	store := openerStore{&localLikeStore{objects: map[string][]byte{
		"captures/org=1/exports/cex_a/data/part-00000.jsonl.gz": []byte("part"),
		"captures/org=1/rec.json.gz":                            gz.Bytes(),
	}}}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, openerFactory{store}, nil, zerolog.Nop()), nil, nil)

	w := get(h.ExportFile, admin1, fileParams("cex_a", "data/part-00000.jsonl.gz"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "part", w.Body.String())
	require.Equal(t, "4", w.Header().Get("Content-Length"))

	// The record is decompressed as it streams; its length is not known up front.
	w = get(h.RecordRaw, admin1, gin.Params{{Key: "executionId", Value: "exec_1"}})
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"request":{}}`, w.Body.String())
	require.Empty(t, w.Header().Get("Content-Length"))
}

func TestExportFileShorterThanRecordedIsRefused(t *testing.T) {
	h := downloadFixture(t)
	repo := h.svc.Repo().(*downloadRepo)
	// The part was recorded at 4 bytes; on disk it is now 2 and reads to an
	// ordinary EOF.
	store := openerStore{&localLikeStore{objects: map[string][]byte{
		"captures/org=1/exports/cex_a/data/part-00000.jsonl.gz": []byte("pa"),
		"captures/org=1/exports/cex_a/manifest.json":            []byte(`{"m":1}`),
	}}}
	h = NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, openerFactory{store}, nil, zerolog.Nop()), nil, nil)

	w := get(h.ExportFile, admin1, fileParams("cex_a", "data/part-00000.jsonl.gz"))
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Contains(t, w.Body.String(), "storage_integrity")
	require.NotContains(t, w.Body.String(), "recorded")
	require.Empty(t, w.Header().Get("Content-Disposition"))
	// A file that matches its record is served.
	w = get(h.ExportFile, admin1, fileParams("cex_a", "manifest.json"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, `{"m":1}`, w.Body.String())
}

func TestRecordRawRefusesNonGzipObjects(t *testing.T) {
	h := downloadFixture(t)
	repo := h.svc.Repo().(*downloadRepo)
	for name, body := range map[string][]byte{
		"empty":            {},
		"one byte":         {0x1f},
		"magic only":       {0x1f, 0x8b},
		"truncated header": {0x1f, 0x8b, 0x08, 0x00},
		"plain json":       []byte(`{"request":{}}`),
	} {
		store := openerStore{&localLikeStore{objects: map[string][]byte{"captures/org=1/rec.json.gz": body}}}
		hh := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, openerFactory{store}, nil, zerolog.Nop()), nil, nil)
		w := get(hh.RecordRaw, admin1, gin.Params{{Key: "executionId", Value: "exec_1"}})
		require.Equal(t, http.StatusInternalServerError, w.Code, name)
		require.Contains(t, w.Body.String(), "storage_integrity", name)
		require.Empty(t, w.Header().Get("Content-Disposition"), name)
	}
}

func TestFileLinkEscapesSegments(t *testing.T) {
	require.Equal(t, "v1/me/captures/exports/cex%20x/files/a%20b/c%3Fd", fileLink(selfExportsLink, "cex x", "a b/c?d"))
}
