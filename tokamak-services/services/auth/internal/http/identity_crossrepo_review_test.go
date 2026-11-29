package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"tokamak/auth/internal/application"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/repository/postgres"
)

// TestIdentityCrossrepoReviewProducer is an opt-in loopback-only contract peer.
// Synthetic realm only: this is not a Keycloak/browser/Slack production proof.
func TestIdentityCrossrepoReviewProducer(t *testing.T) {
	if os.Getenv("IDENTITY_CROSSREPO_REVIEW") != "1" {
		t.Skip("cross-repo runner opt-in required")
	}
	control := os.Getenv("IDENTITY_CROSSREPO_CONTROL")
	if len(control) < 32 {
		t.Fatal("ephemeral control secret required")
	}
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn != "postgres://test:test@localhost:55444/tokamak_review?sslmode=disable" {
		t.Fatal("dedicated review DSN required")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	// The only simulated peer is the realm. Both repositories validate its real
	// RS256 signatures; authorization and directory responses are never mocked.
	var realmSign func(string, string, jwt.MapClaims) string
	type grant struct{ subject, nonce, challenge, redirect string }
	grants := map[string]grant{}
	var realmMu sync.Mutex
	exchanges := 0
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/protocol/openid-connect/certs":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{"kid": "k1", "kty": "RSA", "use": "sig", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		case "/protocol/openid-connect/auth":
			q := r.URL.Query()
			redirect, e := url.Parse(q.Get("redirect_uri"))
			subject := q.Get("login_hint")
			if e != nil || redirect.Scheme != "http" || redirect.Hostname() != "127.0.0.1" || redirect.Path != "/v1/auth/tokamak/callback" || q.Get("client_id") != "example-app" || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" || q.Get("state") == "" || (subject != "bob" && subject != "alice" && subject != "mallory") {
				http.Error(w, "invalid synthetic authorization", 400)
				return
			}
			code := uuid.NewString()
			realmMu.Lock()
			grants[code] = grant{subject, q.Get("nonce"), q.Get("code_challenge"), redirect.String()}
			realmMu.Unlock()
			target := redirect.Query()
			target.Set("code", code)
			target.Set("state", q.Get("state"))
			redirect.RawQuery = target.Encode()
			http.Redirect(w, r, redirect.String(), http.StatusFound)
		case "/protocol/openid-connect/token":
			if r.Method != "POST" || r.ParseForm() != nil {
				http.Error(w, "invalid token request", 400)
				return
			}
			realmMu.Lock()
			g, ok := grants[r.Form.Get("code")]
			delete(grants, r.Form.Get("code"))
			realmMu.Unlock()
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if !ok || r.Form.Get("client_id") != "example-app" || r.Form.Get("client_secret") != "crossrepo-secret" || r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("redirect_uri") != g.redirect || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
				http.Error(w, "invalid synthetic exchange", 400)
				return
			}
			email := g.subject + "@acme.test"
			if g.subject == "mallory" {
				email = "mallory@else.test"
			}
			access := realmSign(g.subject, email, jwt.MapClaims{"aud": "example-app", "azp": "example-app"})
			id := realmSign(g.subject, email, jwt.MapClaims{"aud": "example-app", "azp": "example-app", "nonce": g.nonce, "auth_time": time.Now().Unix()})
			realmMu.Lock()
			exchanges++
			realmMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": access, "id_token": id, "token_type": "Bearer"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(jwks.Close)
	issuer := jwks.URL

	schema := "crossrepo_review_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cleanupDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer cleanupDB.Close()
		if _, err := cleanupDB.Exec(`DROP SCHEMA IF EXISTS "` + schema + `" CASCADE`); err != nil {
			t.Error(err)
			return
		}
		var exists bool
		if err := cleanupDB.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname=$1)", schema).Scan(&exists); err != nil || exists {
			t.Errorf("producer schema cleanup failed: exists=%v err=%v", exists, err)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DBDSN: dsn, DBSchema: schema, JWTSecret: "test-only-signing-secret-at-least-32-bytes", JWTIssuer: "tokamak-auth",
		EncryptionSecret: "0123456789abcdef0123456789abcdef", MCP: application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"},
		KeycloakEnabled: true, KeycloakJWKSURL: jwks.URL + "/protocol/openid-connect/certs", KeycloakIssuer: issuer, KeycloakClientID: "tokamak-client", KeycloakClockSkew: time.Second,
		Applications: "example-app=example-app=Example app,crossrepo-other=crossrepo-other=Other review app", AppEligibilityTTL: 5 * time.Minute}
	store, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: dsn, Schema: schema, JWTSecret: cfg.JWTSecret, JWTIssuer: cfg.JWTIssuer, EncryptionSecret: cfg.EncryptionSecret})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	parsedDSN, _ := url.Parse(dsn)
	query := parsedDSN.Query()
	query.Set("search_path", schema)
	parsedDSN.RawQuery = query.Encode()
	db, err := sql.Open("pgx", parsedDSN.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for id, name := range map[int64]string{911: "acme", 912: "beta"} {
		if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: id, PublicID: "org_" + name, Name: name, Slug: name}); err != nil {
			t.Fatal(err)
		}
	}
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	sign := func(subject, email string, claims jwt.MapClaims) string {
		t.Helper()
		base := jwt.MapClaims{"iss": issuer, "sub": subject, "email": email, "email_verified": true, "name": subject,
			"iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix()}
		for k, v := range claims {
			base[k] = v
		}
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, base)
		token.Header["kid"] = "k1"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	realmSign = sign
	session := func(subject, email string) string {
		return sign(subject, email, jwt.MapClaims{"azp": "tokamak-client", "aud": "account"})
	}
	appToken := func(subject, email string) string {
		return sign(subject, email, jwt.MapClaims{"azp": "example-app", "aud": []string{"example-app", "account"}})
	}
	call := func(method, path, bearer string, headers map[string]string, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range headers {
			request.Header.Set(k, v)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	decode := func(recorder *httptest.ResponseRecorder, expected int) map[string]any {
		t.Helper()
		if recorder.Code != expected {
			t.Fatalf("status=%d want=%d body=%s", recorder.Code, expected, recorder.Body.String())
		}
		out := map[string]any{}
		if recorder.Body.Len() > 0 {
			if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}

	// Sign everyone in once, as the web app would, then place them.
	people := map[string]string{"alice": "alice@acme.test", "bob": "bob@acme.test", "mallory": "mallory@else.test"}
	for subject, email := range people {
		decode(call("GET", "/api/auth/identity", session(subject, email), nil, ""), 200)
	}
	userID := func(subject string) (int64, string) {
		var id int64
		var public string
		if err := db.QueryRow(`SELECT id, public_id FROM users WHERE subject = $1`, subject).Scan(&id, &public); err != nil {
			t.Fatal(err)
		}
		return id, public
	}
	alice, _ := userID("alice")
	bob, _ := userID("bob")
	for _, m := range []struct {
		org  int64
		user int64
		role string
	}{{911, alice, "owner"}, {912, alice, "owner"}, {911, bob, "member"}, {912, bob, "member"}} {
		if err := store.SyncMembershipMirror(ctx, m.org, m.user, m.role); err != nil {
			t.Fatal(err)
		}
	}

	ownerToken := session("alice", people["alice"])
	decode(call("PUT", "/auth/apps/organization", ownerToken, nil, `{"organization_id":911,"application_id":"example-app","enabled":true}`), 200)
	issued := decode(call("POST", "/auth/apps/directory-tokens", ownerToken, nil, `{"organization_id":911,"application_id":"example-app","name":"crossrepo-review"}`), 201)
	decode(call("PUT", "/auth/apps/organization", ownerToken, nil, `{"organization_id":911,"application_id":"crossrepo-other","enabled":true}`), 200)
	otherIssued := decode(call("POST", "/auth/apps/directory-tokens", ownerToken, nil, `{"organization_id":911,"application_id":"crossrepo-other","name":"crossrepo-other-review"}`), 201)
	_, bobPublic := userID("bob")
	stop := make(chan struct{})
	var once sync.Once
	mux := http.NewServeMux()
	mux.Handle("/", router)
	mux.HandleFunc("/__review/", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Review-Control") != control {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		if req.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var err error
		switch req.URL.Path {
		case "/__review/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "token": appToken("bob", people["bob"]), "owner_token": appToken("alice", people["alice"]), "directory_token": issued["secret"].(string), "other_directory_token": otherIssued["secret"].(string), "organization": "org_acme", "account": bobPublic, "subject": "bob", "email": people["bob"]})
			return
		case "/__review/realm-stats":
			realmMu.Lock()
			n := exchanges
			realmMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]int{"confidential_exchanges": n})
			return
		case "/__review/remove":
			_, err = db.ExecContext(req.Context(), "DELETE FROM memberships WHERE organization_id=911 AND user_id=$1", bob)
		case "/__review/restore":
			err = store.SyncMembershipMirror(req.Context(), 911, bob, "member")
		case "/__review/suspend":
			_, err = store.SetUserDisabled(req.Context(), bob, true)
		case "/__review/inverse":
			// Earlier xid mutates LAST: producer feed must be suspended, restored,
			// whereas its current authoritative member remains suspended.
			var tx *sql.Tx
			tx, err = db.BeginTx(req.Context(), nil)
			if err == nil {
				defer tx.Rollback()
				var xid string
				err = tx.QueryRowContext(req.Context(), "SELECT pg_current_xact_id()::text").Scan(&xid)
				if err == nil {
					_, err = store.SetUserDisabled(req.Context(), bob, false)
				}
				if err == nil {
					_, err = tx.ExecContext(req.Context(), "UPDATE users SET disabled_at=now() WHERE id=$1", bob)
				}
				if err == nil {
					err = tx.Commit()
				}
			}
		case "/__review/disable":
			result := call("PUT", "/auth/apps/organization", ownerToken, nil, `{"organization_id":911,"application_id":"example-app","enabled":false}`)
			if result.Code != 200 {
				err = fmt.Errorf("disable status %d", result.Code)
			}
		case "/__review/stop":
			once.Do(func() { close(stop) })
		default:
			http.NotFound(w, req)
			return
		}
		if err != nil {
			t.Error(err)
			http.Error(w, "synthetic mutation failed", 500)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	fmt.Println("IDENTITY_CROSSREPO_READY=" + srv.URL)
	select {
	case <-stop:
	case <-time.After(3 * time.Minute):
		t.Error("cross-repo runner timed out")
	}
}
