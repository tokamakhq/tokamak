package postgres_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"github.com/google/uuid"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/mcpgrant"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

type mcpSQLStore struct {
	*postgres.Store
	db          *sql.DB
	dsn, schema string
}

func openMCPTestStore(t *testing.T) *mcpSQLStore {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "mcp_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := authdatabase.RunMigrations(context.Background(), authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.OpenStore(context.Background(), postgres.StoreConfig{DSN: dsn, Schema: schema, JWTSecret: "test-signing-secret", JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema+",public")
	parsed.RawQuery = query.Encode()
	db, err := sql.Open("pgx", parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(); _, _ = db.Exec(`DROP SCHEMA "` + schema + `" CASCADE`); _ = db.Close() })
	return &mcpSQLStore{Store: store, db: db, dsn: dsn, schema: schema}
}

func mcpTestService(t *testing.T) (*mcpSQLStore, *application.MCPService, identity.User, application.MCPAuthorizeRequest, string) {
	t.Helper()
	store := openMCPTestStore(t)
	ctx := context.Background()
	user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "test", Issuer: "test", Subject: "mcp-owner", Email: "owner@example.test", Name: "MCP owner"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 901, PublicID: "org_mcp_test", Slug: "mcp-test", Name: "MCP test"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncMembershipMirror(ctx, 901, user.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, 901, true); err != nil {
		t.Fatal(err)
	}
	service, err := application.NewMCPService(store, application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("v", 64)
	digest := sha256.Sum256([]byte(verifier))
	request := application.MCPAuthorizeRequest{ClientID: "tokamak-cli", RedirectURI: "http://127.0.0.1:31234/callback", ResponseType: "code", CodeChallenge: base64.RawURLEncoding.EncodeToString(digest[:]), CodeChallengeMethod: "S256", Resource: service.Resource(), Scope: insightsaccess.UsageRead + " " + insightsaccess.InsightsRead, State: strings.Repeat("s", 32), OrganizationID: 901}
	return store, service, user, request, verifier
}

func mcpTestToken(t *testing.T, service *application.MCPService, userID int64, request application.MCPAuthorizeRequest, verifier string) (application.MCPTokenResponse, application.MCPTokenRequest) {
	t.Helper()
	redirect, err := service.Authorize(context.Background(), userID, request)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("state") != request.State || parsed.Query().Get("iss") != service.PublicURL() {
		t.Fatal("OAuth state or issuer lost")
	}
	exchange := application.MCPTokenRequest{GrantType: "authorization_code", ClientID: request.ClientID, Resource: request.Resource, RedirectURI: request.RedirectURI, Code: parsed.Query().Get("code"), CodeVerifier: verifier}
	response, err := service.Exchange(context.Background(), exchange)
	if err != nil {
		t.Fatal(err)
	}
	return response, exchange
}

func TestMCPGrantLifecycle(t *testing.T) {
	store, service, user, request, verifier := mcpTestService(t)
	ctx := context.Background()
	token, _ := mcpTestToken(t, service, user.ID, request, verifier)
	resolved, err := service.Resolve(ctx, token.AccessToken)
	if err != nil || resolved.UserID != user.ID || resolved.Grant.OrganizationID != 901 || resolved.Email != user.Email {
		t.Fatalf("identity: %+v, %v", resolved, err)
	}
	if token.ExpiresIn != 900 {
		t.Fatalf("expiry: %d", token.ExpiresIn)
	}
	if _, ok, _ := store.IdentityFromBearer(ctx, token.AccessToken); ok {
		t.Fatal("MCP token accepted as normal credential")
	}
	if _, err := service.Resolve(ctx, token.RefreshToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("refresh accepted as access: %v", err)
	}
	grants, err := service.List(ctx, user.ID, 901)
	if err != nil || len(grants) != 1 || grants[0].LastUsedAt == nil {
		t.Fatalf("list: %+v %v", grants, err)
	}
	if err := service.Revoke(ctx, user.ID+999, token.GrantID); !errors.Is(err, mcpgrant.ErrNotFound) {
		t.Fatalf("foreign revoke: %v", err)
	}
	if _, err := service.Resolve(ctx, token.AccessToken); err != nil {
		t.Fatal("foreign actor revoked grant")
	}
	refresh := application.MCPTokenRequest{GrantType: "refresh_token", ClientID: "tokamak-cli", Resource: request.Resource, RefreshToken: token.RefreshToken}
	rotated, err := service.Exchange(ctx, refresh)
	if err != nil || rotated.RefreshToken == token.RefreshToken {
		t.Fatalf("rotation: %v", err)
	}
	if _, err := service.Exchange(ctx, refresh); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("replay accepted: %v", err)
	}
	if _, err := service.Resolve(ctx, rotated.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatal("refresh replay did not revoke family")
	}
}

func TestMCPRequiresLiveVerifiedEmail(t *testing.T) {
	store, service, user, request, verifier := mcpTestService(t)
	ctx := context.Background()
	token, _ := mcpTestToken(t, service, user.ID, request, verifier)
	redirect, err := service.Authorize(ctx, user.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	callback, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email_verified = false WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authorize(ctx, user.ID, request); !errors.Is(err, mcpgrant.ErrForbidden) {
		t.Fatalf("unverified account authorized: %v", err)
	}
	if _, err := service.Resolve(ctx, token.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("unverified account resolved: %v", err)
	}
	for _, exchange := range []application.MCPTokenRequest{
		{GrantType: "refresh_token", ClientID: request.ClientID, Resource: request.Resource, RefreshToken: token.RefreshToken},
		{GrantType: "authorization_code", ClientID: request.ClientID, Resource: request.Resource, Code: callback.Query().Get("code"), RedirectURI: request.RedirectURI, CodeVerifier: verifier},
	} {
		if _, err := service.Exchange(ctx, exchange); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
			t.Fatalf("unverified account exchanged %s: %v", exchange.GrantType, err)
		}
	}
	if err := service.Revoke(ctx, user.ID, uuid.NewString()); !errors.Is(err, mcpgrant.ErrNotFound) {
		t.Fatalf("unknown revoke: %v", err)
	}
}

func TestMCPConnectionLimitIsAtomicAndReleasable(testContext *testing.T) {
	_, service, user, request, _ := mcpTestService(testContext)
	for range mcpgrant.MaxActiveConnections - 1 {
		if _, err := service.Authorize(context.Background(), user.ID, request); err != nil {
			testContext.Fatal(err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() { <-start; _, err := service.Authorize(context.Background(), user.ID, request); results <- err }()
	}
	close(start)
	success, limited := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if errors.Is(err, mcpgrant.ErrConnectionLimit) {
			limited++
		} else {
			testContext.Fatal(err)
		}
	}
	if success != 1 || limited != 1 {
		testContext.Fatalf("connection race: success=%d limited=%d", success, limited)
	}
	grants, err := service.List(context.Background(), user.ID, request.OrganizationID)
	if err != nil {
		testContext.Fatal(err)
	}
	if len(grants) != mcpgrant.MaxActiveConnections {
		testContext.Fatalf("connections=%d", len(grants))
	}
	if err := service.Revoke(context.Background(), user.ID, grants[0].ID); err != nil {
		testContext.Fatal(err)
	}
	if _, err := service.Authorize(context.Background(), user.ID, request); err != nil {
		testContext.Fatal(err)
	}
}

func TestMCPCleanupPreservesRefreshReplayEvidence(testContext *testing.T) {
	store, service, user, request, verifier := mcpTestService(testContext)
	token, _ := mcpTestToken(testContext, service, user.ID, request, verifier)
	refresh := application.MCPTokenRequest{GrantType: "refresh_token", ClientID: request.ClientID, Resource: request.Resource, RefreshToken: token.RefreshToken}
	rotated, err := service.Exchange(context.Background(), refresh)
	if err != nil {
		testContext.Fatal(err)
	}
	if err := store.CleanupMCPGrants(context.Background(), time.Now().Add(16*time.Minute)); err != nil {
		testContext.Fatal(err)
	}
	var accessCount, refreshCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FILTER(WHERE kind='access'), COUNT(*) FILTER(WHERE kind='refresh') FROM mcp_read_tokens WHERE grant_id=$1`, token.GrantID).Scan(&accessCount, &refreshCount); err != nil {
		testContext.Fatal(err)
	}
	if accessCount != 0 || refreshCount != 2 {
		testContext.Fatalf("cleanup access=%d refresh=%d", accessCount, refreshCount)
	}
	if _, err := service.Exchange(context.Background(), refresh); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		testContext.Fatalf("replay evidence lost: %v", err)
	}
	if _, err := service.Exchange(context.Background(), application.MCPTokenRequest{GrantType: "refresh_token", ClientID: request.ClientID, Resource: request.Resource, RefreshToken: rotated.RefreshToken}); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		testContext.Fatalf("replayed family survived: %v", err)
	}
	if err := store.CleanupMCPGrants(context.Background(), time.Now().Add(8*24*time.Hour)); err != nil {
		testContext.Fatal(err)
	}
	var remaining int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM mcp_read_tokens WHERE grant_id=$1`, token.GrantID).Scan(&remaining); err != nil {
		testContext.Fatal(err)
	}
	if remaining != 0 {
		testContext.Fatal("revoked grant credentials were retained beyond cleanup window")
	}
}

func TestMCPAuthorizationProofAndReplay(t *testing.T) {
	_, service, user, request, verifier := mcpTestService(t)
	ctx := context.Background()
	redirect, err := service.Authorize(ctx, user.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(redirect)
	exchange := application.MCPTokenRequest{GrantType: "authorization_code", ClientID: request.ClientID, Resource: request.Resource, RedirectURI: request.RedirectURI, Code: parsed.Query().Get("code"), CodeVerifier: strings.Repeat("x", 64)}
	if _, err := service.Exchange(ctx, exchange); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("wrong verifier: %v", err)
	}
	exchange.CodeVerifier = verifier
	exchange.RedirectURI = "http://127.0.0.1:45678/callback"
	if _, err := service.Exchange(ctx, exchange); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("redirect substitution: %v", err)
	}
	exchange.RedirectURI = request.RedirectURI
	token, err := service.Exchange(ctx, exchange)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Exchange(ctx, exchange); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("code reused: %v", err)
	}
	if _, err := service.Resolve(ctx, token.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatal("code replay did not revoke issued grant")
	}
}

func TestMCPRefreshRace(t *testing.T) {
	_, service, user, request, verifier := mcpTestService(t)
	token, _ := mcpTestToken(t, service, user.ID, request, verifier)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, err := service.Exchange(context.Background(), application.MCPTokenRequest{GrantType: "refresh_token", ClientID: request.ClientID, Resource: request.Resource, RefreshToken: token.RefreshToken})
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, mcpgrant.ErrInvalidGrant) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("refresh successes: %d", successes)
	}
}

func TestMCPGrantLiveBoundaries(t *testing.T) {
	for _, change := range []string{"disabled", "removed", "archived", "deleted_org", "revoked", "expired", "service"} {
		t.Run(change, func(t *testing.T) {
			store, service, user, request, verifier := mcpTestService(t)
			ctx := context.Background()
			token, _ := mcpTestToken(t, service, user.ID, request, verifier)
			var err error
			switch change {
			case "disabled":
				_, err = store.SetUserDisabled(ctx, user.ID, true)
			case "removed":
				_, err = store.db.ExecContext(ctx, `UPDATE memberships SET status = 'inactive' WHERE user_id = $1 AND organization_id = 901`, user.ID)
			case "archived":
				_, err = store.db.ExecContext(ctx, `UPDATE organizations SET archived_at = now() WHERE id = 901`)
			case "deleted_org":
				_, err = store.db.ExecContext(ctx, `UPDATE organizations SET deleted_at = now() WHERE id = 901`)
			case "revoked":
				err = service.Revoke(ctx, user.ID, token.GrantID)
			case "expired":
				_, err = store.db.ExecContext(ctx, `UPDATE mcp_read_tokens SET expires_at = $1`, time.Now().Add(-time.Minute))
			case "service":
				_, err = store.db.ExecContext(ctx, `UPDATE users SET principal_kind = 'service' WHERE id = $1`, user.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Resolve(ctx, token.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
				t.Fatalf("live boundary ignored: %v", err)
			}
		})
	}
}

func TestMCPOrganizationIsPinned(t *testing.T) {
	store, service, user, request, verifier := mcpTestService(t)
	ctx := context.Background()
	foreign := request
	foreign.OrganizationID = 999
	if _, err := service.Authorize(ctx, user.ID, foreign); !errors.Is(err, mcpgrant.ErrForbidden) {
		t.Fatalf("foreign org: %v", err)
	}
	token, _ := mcpTestToken(t, service, user.ID, request, verifier)
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET active_organization_id = NULL, email = 'renamed@example.test' WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	resolved, err := service.Resolve(ctx, token.AccessToken)
	if err != nil || resolved.Grant.OrganizationID != 901 || resolved.Email != "renamed@example.test" {
		t.Fatalf("binding or live email: %+v %v", resolved, err)
	}
}
