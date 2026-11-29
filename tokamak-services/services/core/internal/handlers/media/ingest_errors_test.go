package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	domainmedia "tokamak/core/internal/domain/media"
	"tokamak/core/internal/middleware"
)

const sensitiveMediaMarker = "sensitive-media-canary"

type failingMediaRepository struct {
	scopedRepository
	lookupErr error
	createErr error
}

func (r *failingMediaRepository) FindByHash(context.Context, domainmedia.Scope, string) (*domainmedia.MediaObject, error) {
	return nil, r.lookupErr
}
func (r *failingMediaRepository) Create(context.Context, *domainmedia.MediaObject) error {
	return r.createErr
}

type failingMediaStorage struct {
	fixtureStorage
	err error
}

func (s failingMediaStorage) Upload(context.Context, string, io.Reader, int64, string) error {
	return s.err
}

type failingMediaFetcher struct{ err error }

func (f failingMediaFetcher) Fetch(context.Context, string, int64) ([]byte, error) { return nil, f.err }

func TestIngestErrorsAreClassifiedAndRedacted(t *testing.T) {
	for _, path := range []string{"/v1/media", "/v1/media/upload", "/v1/files"} {
		for _, stage := range []string{"empty", "lookup", "upload", "create"} {
			t.Run(path+"/"+stage, func(t *testing.T) {
				repo := &failingMediaRepository{}
				storage := failingMediaStorage{}
				cause := errors.New("https://example.invalid/?token=" + sensitiveMediaMarker)
				want := http.StatusInternalServerError
				wantOperation := stage
				switch stage {
				case "empty":
					want = http.StatusBadRequest
					wantOperation = "validate"
				case "lookup":
					// A typed repository error's message/cause must not reach the client or log.
					repo.lookupErr = platformerrors.NewError(context.Background(), platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, sensitiveMediaMarker, cause, "")
				case "upload":
					storage.err = cause
				case "create":
					repo.createErr = cause
				}
				var logs bytes.Buffer
				engine := ingestErrorEngine(repo, storage, nil, &logs)
				request := ingestErrorRequest(t, path, stage == "empty")
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				assertIngestFailure(t, response, logs.String(), want, wantOperation)
			})
		}
	}
}

func TestIngestRemoteAndValidationErrorsAreSafe(t *testing.T) {
	for _, test := range []struct {
		name      string
		source    domainmedia.Source
		fetchErr  error
		status    int
		operation string
	}{
		{name: "unknown source", source: domainmedia.Source{Type: sensitiveMediaMarker}, status: 400, operation: "validate"},
		{name: "bad base64", source: domainmedia.Source{Type: "data_url", DataURL: "data:text/plain;base64," + sensitiveMediaMarker}, status: 400, operation: "validate"},
		{name: "encoded size", source: domainmedia.Source{Type: "data_url", DataURL: "data:text/plain;base64," + strings.Repeat("x", 5500)}, status: 400, operation: "validate"},
		{name: "unconfigured fetcher", source: domainmedia.Source{Type: "remote_url", URL: "https://example.invalid/?token=" + sensitiveMediaMarker}, status: 500, operation: "remote_fetch"},
		{name: "blocked source", fetchErr: platformerrors.NewError(context.Background(), platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation, sensitiveMediaMarker, errors.New(sensitiveMediaMarker), ""), status: 400, operation: "remote_fetch"},
		{name: "upstream failure", fetchErr: platformerrors.NewError(context.Background(), platformerrors.LayerInfrastructure, platformerrors.ErrorTypeExternal, sensitiveMediaMarker, errors.New(sensitiveMediaMarker), ""), status: 502, operation: "remote_fetch"},
		{name: "unexpected fetcher error", fetchErr: errors.New(sensitiveMediaMarker), status: 500, operation: "remote_fetch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var fetcher domainmedia.RemoteFetcher
			if test.fetchErr != nil {
				fetcher = failingMediaFetcher{test.fetchErr}
				test.source = domainmedia.Source{Type: "remote_url", URL: "https://example.invalid/?token=" + sensitiveMediaMarker}
			}
			var logs bytes.Buffer
			engine := ingestErrorEngine(&failingMediaRepository{}, failingMediaStorage{}, fetcher, &logs)
			body, err := json.Marshal(domainmedia.IngestRequest{Source: test.source})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/media", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			assertIngestFailure(t, response, logs.String(), test.status, test.operation)
		})
	}
}

func ingestErrorEngine(repo domainmedia.Repository, storage domainmedia.Storage, fetcher domainmedia.RemoteFetcher, logs io.Writer) *gin.Engine {
	logger := zerolog.New(logs)
	service := domainmedia.NewService(&domainmedia.MediaConfig{MaxMediaBytes: 1024, RetentionDays: 1}, repo, storage, fetcher, logger)
	route := NewMediaRoute(NewMediaHandler(&config.Config{MediaMaxBytes: 1024}, service, logger), fixtureGate{contract.Principal{ID: 42, OrgID: 9, Type: contract.PrincipalUser}})
	engine := gin.New()
	engine.Use(middlewares.RequestID())
	route.RegisterRouter(engine.Group("/v1"))
	return engine
}

func ingestErrorRequest(t *testing.T, path string, empty bool) *http.Request {
	t.Helper()
	if path == "/v1/media" {
		data := "Zml4dHVyZQ=="
		if empty {
			data = ""
		}
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"source":{"type":"data_url","data_url":"data:text/plain;base64,`+data+`"},"filename":"`+sensitiveMediaMarker+`"}`))
		request.Header.Set("Content-Type", "application/json")
		return request
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", sensitiveMediaMarker)
	if err != nil {
		t.Fatal(err)
	}
	if !empty {
		if _, err := io.WriteString(part, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

func assertIngestFailure(t *testing.T, response *httptest.ResponseRecorder, logs string, status int, operation string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status %d, want %d: %s", response.Code, status, response.Body.String())
	}
	var body struct {
		Error, Code, Message string
		RequestID            string `json:"request_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error != "failed to ingest media" || body.Message == "" || body.RequestID == "" || body.RequestID != response.Header().Get("X-Request-Id") {
		t.Fatalf("missing safe diagnostics: %+v", body)
	}
	if _, err := uuid.Parse(body.Code); err != nil {
		t.Fatalf("missing error UUID: %+v", body)
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(logs), &event); err != nil {
		t.Fatalf("expected one structured diagnostic: %s: %v", logs, err)
	}
	if event["error_uuid"] != body.Code || event["request_id"] != body.RequestID || event["operation"] != operation || event["error_type"] == "" {
		t.Fatalf("uncorrelated diagnostic: %v", event)
	}
	wantLevel := "warn"
	if status >= 500 {
		wantLevel = "error"
	}
	if event["level"] != wantLevel {
		t.Fatalf("log level %v, want %s", event["level"], wantLevel)
	}
	if strings.Contains(response.Body.String()+logs, sensitiveMediaMarker) {
		t.Fatal("sensitive input/cause leaked")
	}
}
