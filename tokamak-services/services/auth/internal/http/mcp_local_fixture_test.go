package httpapi

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/repository/postgres"
)

func TestMCPLocalStackFixture(testContext *testing.T) {
	output := os.Getenv("TOKAMAK_MCP_LOCAL_FIXTURE_FILE")
	if output == "" {
		testContext.Skip("explicit disposable-stack fixture output not requested")
	}
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Hostname() != "127.0.0.1" || parsed.Path != "/tokamak_mcp_test" || !filepath.IsAbs(output) || !strings.HasPrefix(output, os.TempDir()+string(os.PathSeparator)) {
		testContext.Fatal("fixture requires a loopback tokamak_mcp_test database and absolute temporary output path")
	}
	ctx := context.Background()
	secret := "synthetic-mcp-e2e-signing-not-a-real-secret"
	store, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: dsn, Schema: "mcp_e2e", JWTSecret: secret, JWTIssuer: "tokamak-auth", EncryptionSecret: "synthetic-mcp-e2e-encryption-secret"})
	if err != nil {
		testContext.Fatal(err)
	}
	defer store.Close()
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 901, PublicID: "org_mcp_e2e", Name: "Synthetic MCP Studio", Slug: "mcp-e2e"}); err != nil {
		testContext.Fatal(err)
	}
	type fixture struct {
		ID    int64  `json:"id"`
		Email string `json:"email"`
		Role  string `json:"role"`
		Login string `json:"login"`
	}
	fixtures := []fixture{}
	for _, role := range []string{"owner", "admin", "billing_admin", "member"} {
		email := role + "@example.test"
		user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "local", Issuer: "tokamak-auth", Subject: "mcp-e2e-" + role, Email: email, Name: role})
		if err != nil {
			testContext.Fatal(err)
		}
		if err := store.SyncMembershipMirror(ctx, 901, user.ID, role); err != nil {
			testContext.Fatal(err)
		}
		if role == "owner" {
			if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, 901, true); err != nil {
				testContext.Fatal(err)
			}
		}
		login, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": "tokamak-auth", "sub": user.Subject, "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(secret))
		if err != nil {
			testContext.Fatal(err)
		}
		fixtures = append(fixtures, fixture{ID: user.ID, Email: email, Role: role, Login: login})
	}
	encoded, err := json.Marshal(fixtures)
	if err != nil {
		testContext.Fatal(err)
	}
	file, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		testContext.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(encoded); err != nil {
		testContext.Fatal(err)
	}
}
