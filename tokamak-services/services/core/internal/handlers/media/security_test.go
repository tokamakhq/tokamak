package media

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"tokamak/contract"
	"tokamak/core/internal/config"
	domainmedia "tokamak/core/internal/domain/media"
)

type scopedRepository struct{ object *domainmedia.MediaObject }

func (repository *scopedRepository) FindByHash(context.Context, domainmedia.Scope, string) (*domainmedia.MediaObject, error) {
	return nil, nil
}
func (repository *scopedRepository) Create(_ context.Context, object *domainmedia.MediaObject) error {
	repository.object = object
	return nil
}
func (repository *scopedRepository) GetByID(_ context.Context, scope domainmedia.Scope, id string) (*domainmedia.MediaObject, error) {
	return repository.object, nil
}

type fixtureStorage struct{}

func (fixtureStorage) Upload(context.Context, string, io.Reader, int64, string) error { return nil }
func (fixtureStorage) Download(context.Context, string) (io.ReadCloser, string, error) {
	return io.NopCloser(strings.NewReader("fixture")), "text/html", nil
}

type fixtureGate struct{ principal contract.Principal }

func (gate fixtureGate) RequireAuth() gin.HandlerFunc {
	return func(context *gin.Context) {
		if gate.principal.ID == 0 {
			context.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		contract.SetAuthorizedRequest(context, contract.AuthorizedRequest{Principal: gate.principal})
		context.Next()
	}
}
func (gate fixtureGate) WithAppUserAuthChain(handlers ...gin.HandlerFunc) []gin.HandlerFunc {
	return append([]gin.HandlerFunc{gate.RequireAuth()}, handlers...)
}

func mediaEngine(repository *scopedRepository, principal contract.Principal) *gin.Engine {
	cfg := &config.Config{MediaMaxBytes: 1024, MediaProxyDownload: true, MediaS3URLEnabled: true, MediaS3PublicEndpoint: "https://public-bucket.example"}
	service := domainmedia.NewService(&domainmedia.MediaConfig{MaxMediaBytes: 1024, RetentionDays: 1}, repository, fixtureStorage{}, nil, zerolog.Nop())
	route := NewMediaRoute(NewMediaHandler(cfg, service, zerolog.Nop()), fixtureGate{principal})
	engine := gin.New()
	route.RegisterRouter(engine.Group("/v1"))
	return engine
}

func TestMediaAttributesOnlyVerifiedPrincipal(t *testing.T) {
	repository := &scopedRepository{}
	engine := mediaEngine(repository, contract.Principal{ID: 42, OrgID: 9, Type: contract.PrincipalUser})
	request := httptest.NewRequest(http.MethodPost, "/v1/media", strings.NewReader(`{"user_id":"victim","source":{"type":"data_url","data_url":"data:text/plain;base64,Zml4dHVyZQ=="}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("ingest: %d %s", response.Code, response.Body.String())
	}
	if repository.object.CreatedBy != "42" || repository.object.OwnerID != 42 || repository.object.OrganizationID != 9 {
		t.Fatal("caller spoofed ownership")
	}
	var result ingestResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(result.URL, "public-bucket") {
		t.Fatal("returned bypass URL")
	}
}

func TestMediaReadAliasesEnforceOwnerAndRetention(t *testing.T) {
	repository := &scopedRepository{object: &domainmedia.MediaObject{ID: "owned", OrganizationID: 9, OwnerID: 42, StorageKey: "owned", RetentionUntil: time.Now().Add(time.Hour)}}
	for _, path := range []string{"/v1/media/owned", "/v1/media/owned/metadata", "/v1/media/public/owned", "/v1/files/owned"} {
		for _, principal := range []contract.Principal{
			{ID: 42, OrgID: 9, Type: contract.PrincipalUser},
			{ID: 43, OrgID: 9, Type: contract.PrincipalUser},
			{ID: 42, OrgID: 10, Type: contract.PrincipalAPIKey},
			{},
		} {
			response := httptest.NewRecorder()
			mediaEngine(repository, principal).ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			want := http.StatusNotFound
			if principal.ID == 0 {
				want = http.StatusUnauthorized
			} else if principal.ID == 42 && principal.OrgID == 9 {
				want = http.StatusOK
			}
			if response.Code != want {
				t.Errorf("%s %+v: status %d, want %d", path, principal, response.Code, want)
			}
			if want == http.StatusOK && response.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatal("owner response is publicly cacheable")
			}
		}
	}
	repository.object.RetentionUntil = time.Now().Add(-time.Second)
	response := httptest.NewRecorder()
	mediaEngine(repository, contract.Principal{ID: 42, OrgID: 9, Type: contract.PrincipalUser}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/media/public/owned", nil))
	if response.Code != http.StatusNotFound {
		t.Fatal("expired media served")
	}
}
