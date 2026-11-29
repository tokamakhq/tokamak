package httpserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/authz/delegation"
	"tokamak/core/internal/config"
	domainmedia "tokamak/core/internal/domain/media"
	"tokamak/core/internal/domain/user"
	gatewayauth "tokamak/core/internal/gateway/auth"
	coreauth "tokamak/core/internal/handlers/auth"
	mediaroute "tokamak/core/internal/handlers/media"
	delegationmiddleware "tokamak/core/internal/handlers/middleware"
	"tokamak/core/internal/middleware"
)

type mediaOwnerRepository struct {
	object *domainmedia.MediaObject
	reads  int
}

func (r *mediaOwnerRepository) FindByHash(context.Context, domainmedia.Scope, string) (*domainmedia.MediaObject, error) {
	r.reads++
	return nil, nil
}
func (r *mediaOwnerRepository) Create(context.Context, *domainmedia.MediaObject) error {
	panic("unused")
}
func (r *mediaOwnerRepository) GetByID(context.Context, domainmedia.Scope, string) (*domainmedia.MediaObject, error) {
	r.reads++
	return r.object, nil
}

type mediaDownloadStorage struct{ reads int }

func (s *mediaDownloadStorage) Upload(context.Context, string, io.Reader, int64, string) error {
	panic("unused")
}
func (s *mediaDownloadStorage) Download(context.Context, string) (io.ReadCloser, string, error) {
	s.reads++
	return io.NopCloser(strings.NewReader("owned fixture")), "text/html", nil
}

type mediaUserRepository struct{ user.Repository }

func (mediaUserRepository) FindByID(_ context.Context, id uint) (*user.User, error) {
	return &user.User{ID: id}, nil
}

type mediaRevocationChecker struct{}

func (mediaRevocationChecker) IsRevoked(string) (bool, error) { return false, nil }

// Exercise the real delegation verifier, principal plumbing and RequireAuth with
// a nonnil user service. A fake gate setting AuthorizedRequest misses the bug:
// RequireAuth also needs the domain principal created by AuthMiddleware.
func TestMediaCompatibilityAliasUsesRealAuthChain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	repo := &mediaOwnerRepository{object: &domainmedia.MediaObject{ID: "owned", OwnerID: 42, OrganizationID: 9, StorageKey: "owned", RetentionUntil: time.Now().Add(time.Hour)}}
	storage := &mediaDownloadStorage{}
	service := domainmedia.NewService(&domainmedia.MediaConfig{}, repo, storage, nil, zerolog.Nop())
	route := mediaroute.NewMediaRoute(mediaroute.NewMediaHandler(&config.Config{}, service, zerolog.Nop()), gatewayauth.NewAuthHandler(user.NewService(mediaUserRepository{}), zerolog.Nop()))
	engine := gin.New()
	engine.Use(delegationmiddleware.AcceptGatewayJWT(delegationmiddleware.AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{"media-test": pub}),
		Revocation:       mediaRevocationChecker{},
	}, nil))
	protected := engine.Group("/")
	protected.Use(middlewares.AuthMiddleware(nil, nil, zerolog.Nop(), "tokamak"), middlewares.PopulateAuthorizedRequest())
	route.RegisterRouter(protected.Group("/v1"))

	mint := func(id, org int64, kind delegation.PrincipalType, key ed25519.PrivateKey) string {
		t.Helper()
		now := time.Now()
		claims := delegation.Claims{
			RegisteredClaims:               jwt.RegisteredClaims{Issuer: delegation.Issuer, Subject: strconv.FormatInt(id, 10), Audience: jwt.ClaimStrings{"tokamak-core"}, ExpiresAt: jwt.NewNumericDate(now.Add(30 * time.Second)), IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), ID: uuid.NewString()},
			TokamakPrincipalType:           kind,
			TokamakPrincipalOrganizationID: org,
			TokamakDelegationPurpose:       contract.PurposeCoreAccess,
			TokamakDelegationPermissions:   []string{"auth_only"},
			TokamakRequestID:               "media-route-test",
		}
		if kind == delegation.PrincipalAPIKey {
			claims.TokamakPrincipalAPIKeyID = "fixture-key"
		}
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		token.Header["kid"] = "media-test"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, bearer string
		expired      bool
		want         int
	}{
		{name: "owner", bearer: mint(42, 9, delegation.PrincipalUser, priv), want: 200},
		{name: "owner API key", bearer: mint(42, 9, delegation.PrincipalAPIKey, priv), want: 200},
		{name: "anonymous with spoofed headers", want: 401},
		{name: "invalid signature", bearer: mint(42, 9, delegation.PrincipalUser, otherKey), want: 401},
		{name: "other owner", bearer: mint(43, 9, delegation.PrincipalUser, priv), want: 404},
		{name: "other organization", bearer: mint(42, 10, delegation.PrincipalUser, priv), want: 404},
		{name: "expired media", bearer: mint(42, 9, delegation.PrincipalUser, priv), expired: true, want: 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.expired {
				repo.object.RetentionUntil = time.Now().Add(-time.Second)
			}
			before := storage.reads
			request := httptest.NewRequest(http.MethodGet, "/v1/media/public/owned", nil)
			if test.bearer != "" {
				request.Header.Set("Authorization", "Bearer "+test.bearer)
			}
			request.Header.Set("X-User-ID", "42")
			request.Header.Set("X-Organization-ID", "9")
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status %d, want %d: %s", response.Code, test.want, response.Body.String())
			}
			if test.want != http.StatusOK {
				if storage.reads != before {
					t.Fatal("denied read accessed storage")
				}
				return
			}
			if response.Body.String() != "owned fixture" {
				t.Fatalf("unexpected body: %s", response.Body.String())
			}
			for header, want := range map[string]string{"Cache-Control": "private, no-store", "X-Content-Type-Options": "nosniff", "Content-Security-Policy": "sandbox; default-src 'none'", "Content-Disposition": "attachment"} {
				if response.Header().Get(header) != want {
					t.Errorf("%s = %q, want %q", header, response.Header().Get(header), want)
				}
			}
		})
	}

	// The gateway's identity-only media policy must leave an orgless principal
	// orgless. Core then refuses it before inspecting the upload or repository,
	// even when request fields or headers nominate a real organization's ID.
	for _, kind := range []delegation.PrincipalType{delegation.PrincipalUser, delegation.PrincipalAPIKey} {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/v1/media"}, {http.MethodPost, "/v1/media/upload"},
			{http.MethodGet, "/v1/media/owned"}, {http.MethodGet, "/v1/media/owned/metadata"},
			{http.MethodGet, "/v1/media/public/owned"}, {http.MethodPost, "/v1/files"}, {http.MethodGet, "/v1/files/owned"},
		} {
			for _, source := range []string{"query", "body"} {
				t.Run("orgless/"+string(kind)+route.method+route.path+"/"+source, func(t *testing.T) {
					path, body := route.path, ""
					if source == "query" {
						path += "?organization_id=9"
					} else {
						body = `{"organization_id":9,"source":{"type":"data_url","data_url":"data:text/plain;base64,Zml4dHVyZQ=="}}`
					}
					request := httptest.NewRequest(route.method, path, strings.NewReader(body))
					request.Header.Set("Authorization", "Bearer "+mint(42, 0, kind, priv))
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("X-Organization-ID", "9")
					beforeRepo, beforeStorage := repo.reads, storage.reads
					response := httptest.NewRecorder()
					engine.ServeHTTP(response, request)
					if response.Code != http.StatusForbidden {
						t.Fatalf("status %d, want 403: %s", response.Code, response.Body.String())
					}
					if repo.reads != beforeRepo || storage.reads != beforeStorage {
						t.Fatal("orgless request reached media repository or storage")
					}
				})
			}
		}
	}
}

// Full mountRoutes constructs every unrelated feature route. Pin the production
// mount here so the real-chain test above cannot silently diverge onto a private
// test-only registration when the v1 aggregator or HTTP server changes.
func TestMediaProductionMountRemainsProtected(t *testing.T) {
	mount := mediaFunctionSource(t, "http_server.go", "mountRoutes")
	for _, want := range []string{"protected.Use(", "middleware.AuthMiddleware(", "middleware.PopulateAuthorizedRequest()", "httpServer.v1Route.RegisterRouter(protected)"} {
		if !strings.Contains(mount, want) {
			t.Fatalf("production protected mount missing %s", want)
		}
	}
	protected := mediaFunctionSource(t, "routes/v1/v1_route.go", "RegisterRouter")
	if !strings.Contains(protected, "v1Route.media.RegisterRouter(v1Router)") {
		t.Fatal("media no longer mounts in protected v1 routes")
	}
	public := mediaFunctionSource(t, "routes/v1/v1_route.go", "RegisterPublicRouter")
	if strings.Contains(public, "v1Route.media.") {
		t.Fatal("media mounted outside the principal-populating protected group")
	}
}

func mediaFunctionSource(t *testing.T, path, name string) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok || function.Name.Name != name {
			continue
		}
		var source bytes.Buffer
		if err := format.Node(&source, fset, function); err != nil {
			t.Fatal(err)
		}
		return source.String()
	}
	t.Fatalf("missing %s in %s", name, path)
	return ""
}
