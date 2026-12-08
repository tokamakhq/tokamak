package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/infrastructure/oidc"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

func TestGoogleStartBindsProofToOriginAndPKCE(t *testing.T) {
	policy := cookieTestPolicy(t, true)
	google := &googleSignIn{provider: &oidc.Google{}, signingKey: sha256.Sum256([]byte("test-signing-key"))}
	handler := func(c *gin.Context) {
		c.Set(refreshPolicyKey, policy)
		if !handleGoogleRoutes(c, authProxyDeps{google: google}) {
			t.Error("route was not handled")
		}
	}
	const app = "https://app.example.com"
	const admin = "https://admin.example.com"
	state := strings.Repeat("s", 32)
	verifier := strings.Repeat("v", 64)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	startBody := `{"state":"` + state + `","code_challenge":"` + challenge + `"}`
	start := tokenRequest(t, handler, http.MethodPost, "/auth/google/start", startBody, "", []string{app})
	requireCredentialCache(t, start)
	if start.Code != http.StatusOK {
		t.Fatalf("start = %d: %s", start.Code, start.Body.String())
	}
	cookies := start.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].Domain != "" {
		t.Fatal("sign-in proof requires a secure host-only HttpOnly cookie")
	}
	var body struct {
		URL string `json:"authorization_url"`
	}
	if err := json.Unmarshal(start.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(body.URL)
	if err != nil {
		t.Fatal(err)
	}
	params := target.Query()
	if params.Get("redirect_uri") != app+"/auth/callback" || params.Get("state") != state ||
		params.Get("nonce") == "" || params.Get("code_challenge") != challenge {
		t.Fatal("Google authorization request lacks browser flow binding")
	}
	cookie := cookies[0].Name + "=" + cookies[0].Value
	for _, tc := range []struct{ origin, verifier string }{
		{admin, verifier},
		{app, strings.Repeat("w", 64)},
	} {
		exchangeBody := `{"code":"test-code","state":"` + state + `","code_verifier":"` + tc.verifier + `"}`
		exchange := tokenRequest(t, handler, http.MethodPost, "/auth/google/token", exchangeBody, cookie, []string{tc.origin})
		requireCredentialCache(t, exchange)
		if exchange.Code != http.StatusUnauthorized {
			t.Fatalf("invalid proof from %s was accepted: %d", tc.origin, exchange.Code)
		}
	}
}

type googleLinkTestProvider struct {
	*oidc.Google
	identity identity.ExternalIdentity
}

func (p googleLinkTestProvider) Exchange(context.Context, string, string, string, string) (identity.ExternalIdentity, error) {
	return p.identity, nil
}

func TestGoogleCallbackLinksExistingPasswordOwner(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	ctx := context.Background()
	schema := "google_link_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = db.Close()
	})
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	const signing = "synthetic-google-link-signing-secret"
	const email = "owner@example.test"
	const password = "Synthetic owner password"
	const app, admin = "https://app.example.com", "https://admin.example.com"
	store, err := authpostgres.OpenStore(ctx, authpostgres.StoreConfig{
		DSN: dsn, Schema: schema, JWTSecret: signing, JWTIssuer: "tokamak",
		EncryptionSecret: "0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hash, err := localpassword.Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := store.SetLocalPassword(ctx, authpostgres.LocalPasswordInput{Email: email, Hash: hash, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsurePlatformOwnerByUserID(ctx, owner.ID); err != nil {
		t.Fatal(err)
	}
	tokens, err := application.NewTokenService(store, store, application.TokenConfig{SigningSecret: signing, Issuer: "tokamak"})
	if err != nil {
		t.Fatal(err)
	}
	passwords, _, _ := newLocalSignInServices(Config{}, store, tokens)
	provider := googleLinkTestProvider{Google: &oidc.Google{}, identity: identity.ExternalIdentity{
		Subject: "google-owner", Issuer: oidc.GoogleIssuer, Email: email, EmailVerified: true,
	}}
	google := &googleSignIn{provider: provider, signingKey: sha256.Sum256([]byte("test-flow-key"))}
	deps := authProxyDeps{google: google, store: store, passwordSvc: passwords, tokenSvc: tokens}
	policy := cookieTestPolicy(t, true)
	handler := func(c *gin.Context) {
		c.Set(refreshPolicyKey, policy)
		handleGoogleRoutes(c, deps)
	}

	state, verifier := strings.Repeat("s", 32), strings.Repeat("v", 64)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	start := func(origin string) string {
		r := tokenRequest(t, handler, http.MethodPost, "/auth/google/start",
			`{"state":"`+state+`","code_challenge":"`+challenge+`"}`, "", []string{origin})
		if r.Code != http.StatusOK {
			t.Fatalf("start = %d", r.Code)
		}
		cookie := r.Result().Cookies()[0]
		return cookie.Name + "=" + cookie.Value
	}
	exchangeBody := `{"state":"` + state + `","code":"test-code","code_verifier":"` + verifier + `"}`
	first := tokenRequest(t, handler, http.MethodPost, "/auth/google/token", exchangeBody, start(admin), []string{admin})
	if first.Code != http.StatusConflict {
		t.Fatalf("existing owner must link: status %d", first.Code)
	}
	cookies := first.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge <= 0 || cookies[0].Value == "" {
		t.Fatalf("callback must send just one active link cookie, got %d", len(cookies))
	}
	proof := cookies[0].Name + "=" + cookies[0].Value
	wrong := tokenRequest(t, handler, http.MethodPost, "/auth/google/link", `{"password":"wrong"}`, proof, []string{admin})
	if wrong.Code != http.StatusUnauthorized || !strings.Contains(wrong.Body.String(), "invalid_credentials") {
		t.Fatalf("wrong password: status %d, body %s", wrong.Code, wrong.Body.String())
	}
	linked := tokenRequest(t, handler, http.MethodPost, "/auth/google/link", `{"password":"`+password+`"}`, proof, []string{admin})
	again := tokenRequest(t, handler, http.MethodPost, "/auth/google/token", exchangeBody, start(app), []string{app})
	for _, result := range []struct {
		name   string
		status int
		body   []byte
	}{
		{"link on admin", linked.Code, linked.Body.Bytes()},
		{"Google session on relay", again.Code, again.Body.Bytes()},
	} {
		if result.status != http.StatusOK {
			t.Fatalf("%s: status %d, body %s", result.name, result.status, result.body)
		}
		var session application.AccessTokenResponse
		if err := json.Unmarshal(result.body, &session); err != nil {
			t.Fatal(err)
		}
		caller, authorized, err := store.IdentityFromBearer(ctx, session.AccessToken)
		admin, adminErr := store.IsPlatformAdmin(ctx, owner.ID)
		if err != nil || !authorized || caller.ID != strconv.FormatInt(owner.ID, 10) || adminErr != nil || !admin {
			t.Fatalf("%s: password account identity or admin standing lost", result.name)
		}
	}
}
