package captureadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/capture"
)

type handlerRepo struct {
	capture.Repository
	mu      sync.Mutex
	dest    *capture.Destination
	records map[string]capture.IndexRow
}

func (r *handlerRepo) GetDestination(context.Context, uint) (capture.Destination, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dest == nil {
		return capture.Destination{}, capture.ErrNotFound
	}
	return *r.dest, nil
}

func (r *handlerRepo) MarkDestinationVerified(_ context.Context, _ uint, _ time.Time, lastErr *string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dest.LastError = lastErr
	return nil
}

func (r *handlerRepo) RecordsInRange(_ context.Context, _ uint, userID string, _, _ time.Time, after capture.RecordCursor, _ int) ([]capture.IndexRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []capture.IndexRow
	for _, row := range r.records {
		if row.ExecutionID > after.ID && (userID == "" || row.UserID == userID) {
			out = append(out, row)
		}
	}
	if after.ID != "" {
		return nil, nil // one page is enough for these fixtures
	}
	return out, nil
}

func (r *handlerRepo) DeleteRecords(_ context.Context, ids []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		delete(r.records, id)
	}
	return nil
}

type handlerStore struct {
	putErr    error
	failKeys  map[string]bool
	putCalled bool
}

func (s *handlerStore) Put(context.Context, string, []byte, string, string) error {
	s.putCalled = true
	return s.putErr
}
func (s *handlerStore) Get(context.Context, string) ([]byte, error) { return []byte("x"), nil }
func (s *handlerStore) Delete(_ context.Context, key string) error {
	if s.failKeys[key] {
		return errors.New("503 from internal-host.corp:9000")
	}
	return nil
}
func (s *handlerStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "", nil
}
func (s *handlerStore) Bucket() string { return "b" }
func (s *handlerStore) Prefix() string { return "" }

type handlerFactory struct{ store *handlerStore }

func (f handlerFactory) Platform() capture.ObjectStore { return f.store }
func (f handlerFactory) ForDestination(context.Context, capture.Destination) (capture.ObjectStore, error) {
	return f.store, nil
}

type handlerCipher struct{}

func (handlerCipher) Encrypt(p, _ string) (string, string, error) { return p, "v1", nil }
func (handlerCipher) Decrypt(_, c, _ string) (string, error)      { return c, nil }

func call(t *testing.T, handle gin.HandlerFunc, orgID int64, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if orgID > 0 {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 1, OrgID: orgID}})
	}
	handle(c)
	return w
}

func TestOrgRoutesRequireAnActiveOrganization(t *testing.T) {
	store := &handlerStore{}
	repo := &handlerRepo{dest: &capture.Destination{OrganizationID: 0, Bucket: "b"}, records: map[string]capture.IndexRow{}}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, handlerFactory{store}, handlerCipher{}, zerolog.Nop()), nil, nil)
	for name, handle := range map[string]gin.HandlerFunc{
		"delete destination": h.DeleteDestination,
		"verify destination": h.VerifyDestination,
		"retry dead letters": h.RetryDeadLetters,
		"purge":              h.Purge,
	} {
		w := call(t, handle, 0, `{"from":"2026-01-01T00:00:00Z","to":"2026-02-01T00:00:00Z"}`)
		require.Equal(t, http.StatusForbidden, w.Code, name)
		require.Contains(t, w.Body.String(), "no active organization", name)
	}
	require.False(t, store.putCalled, "no probe ran against org 0")
}

func TestVerifyDestinationAnswersGenerically(t *testing.T) {
	store := &handlerStore{putErr: errors.New(`operation error S3: PutObject, dial tcp 10.1.2.3:80: <html>internal admin</html>`)}
	repo := &handlerRepo{dest: &capture.Destination{OrganizationID: 5, Bucket: "b", SecretCiphertext: "s", KeyID: "v1"}}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, handlerFactory{store}, handlerCipher{}, zerolog.Nop()), nil, nil)
	w := call(t, h.VerifyDestination, 5, "")
	require.Equal(t, http.StatusOK, w.Code)
	var out struct {
		OK        bool   `json:"ok"`
		Error     string `json:"error"`
		ErrorCode string `json:"error_code"`
		Data      struct {
			LastError *string `json:"last_error"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.False(t, out.OK)
	require.Equal(t, "network", out.ErrorCode)
	require.Contains(t, out.Error, "check bucket, region, credentials and endpoint")
	require.NotNil(t, out.Data.LastError)
	for _, leak := range []string{"10.1.2.3", "internal admin", "dial"} {
		require.NotContains(t, w.Body.String(), leak)
	}
}

func TestPurgeReportsPartialFailure(t *testing.T) {
	now := time.Now().UTC()
	repo := &handlerRepo{records: map[string]capture.IndexRow{}}
	for _, id := range []string{"a", "b", "c"} {
		repo.records[id] = capture.IndexRow{ExecutionID: id, OrganizationID: 5, StorageProvider: capture.DestinationPlatform,
			ObjectKey: "k/" + id, CreatedAt: now}
	}
	store := &handlerStore{failKeys: map[string]bool{"k/b": true}}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, handlerFactory{store}, nil, zerolog.Nop()), nil, nil)
	w := call(t, h.Purge, 5, `{"from":"2026-01-01T00:00:00Z","to":"2099-01-01T00:00:00Z"}`)
	require.Equal(t, http.StatusBadGateway, w.Code)
	var out struct {
		Code string `json:"code"`
		Data struct {
			Deleted int `json:"deleted"`
			Failed  int `json:"failed"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Equal(t, "purge_incomplete", out.Code)
	require.Equal(t, 2, out.Data.Deleted)
	require.Equal(t, 1, out.Data.Failed)
	require.NotContains(t, w.Body.String(), "internal-host")
	require.Len(t, repo.records, 1, "the row whose object failed is kept")

	delete(store.failKeys, "k/b")
	w = call(t, h.Purge, 5, `{"from":"2026-01-01T00:00:00Z","to":"2099-01-01T00:00:00Z"}`)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"deleted":1`)
}

// An agent's captured data can be purged on its own: user_id narrows the
// purge to that principal, and anything but a numeric id is refused.
func TestPurgeNarrowedToOnePrincipal(t *testing.T) {
	now := time.Now().UTC()
	repo := &handlerRepo{records: map[string]capture.IndexRow{}}
	for id, user := range map[string]string{"a": "41", "b": "77", "c": "77"} {
		repo.records[id] = capture.IndexRow{ExecutionID: id, OrganizationID: 5, UserID: user,
			StorageProvider: capture.DestinationPlatform, ObjectKey: "k/" + id, CreatedAt: now}
	}
	h := NewHandler(capture.NewService(capture.Config{Enabled: true}, repo, nil, handlerFactory{&handlerStore{}}, nil, zerolog.Nop()), nil, nil)

	w := call(t, h.Purge, 5, `{"from":"2026-01-01T00:00:00Z","to":"2099-01-01T00:00:00Z","user_id":"not-a-number"}`)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Len(t, repo.records, 3)

	w = call(t, h.Purge, 5, `{"from":"2026-01-01T00:00:00Z","to":"2099-01-01T00:00:00Z","user_id":"77"}`)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"deleted":2`)
	require.Len(t, repo.records, 1)
	require.Contains(t, repo.records, "a", "another principal's record is untouched")
}
