package keycloakdir

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"tokamak/auth/internal/domain/passwordauth"
)

func fakeJWT(claims map[string]any) string {
	raw, _ := json.Marshal(claims)
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

type fakeKeycloak struct {
	t              *testing.T
	serviceTokens  atomic.Int32
	lastGrantForm  url.Values
	lastPut        map[string]any
	deleted        []string
	rejectNextBear bool
	user           map[string]any
}

func (f *fakeKeycloak) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/tokamak/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "client_credentials":
			if r.Form.Get("client_id") != "tokamak-auth" || r.Form.Get("client_secret") != "s3cret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			n := f.serviceTokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "svc-" + string(rune('0'+n)), "expires_in": 300})
		case "password":
			f.lastGrantForm = r.Form
			switch r.Form.Get("password") {
			case "right":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": fakeJWT(map[string]any{"email_verified": true}), "refresh_token": "rt", "token_type": "Bearer", "expires_in": 300, "refresh_expires_in": 1800,
				})
			case "pending":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Account is not fully set up"}`)
			case "disabled":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Account disabled"}`)
			case "noclient":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"unauthorized_client","error_description":"Client not allowed for direct access grants"}`)
			case "boom":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Invalid user credentials"}`)
			}
		}
	})
	mux.HandleFunc("/admin/realms/tokamak/", func(w http.ResponseWriter, r *http.Request) {
		if f.rejectNextBear {
			f.rejectNextBear = false
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer svc-") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/admin/realms/tokamak")
		switch {
		case r.Method == http.MethodPost && path == "/users":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["email"] {
			case "taken@example.com":
				w.WriteHeader(http.StatusConflict)
			case "weak@example.com":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalidPasswordMinLengthMessage","error_description":"Invalid password: minimum length 12."}`)
			default:
				w.Header().Set("Location", "http://kc/admin/realms/tokamak/users/new-id")
				w.WriteHeader(http.StatusCreated)
			}
		case r.Method == http.MethodGet && path == "/users":
			if r.URL.Query().Get("exact") != "true" {
				f.t.Errorf("email lookup must be exact")
			}
			if r.URL.Query().Get("email") == "ann@example.com" {
				_ = json.NewEncoder(w).Encode([]map[string]any{f.user})
				return
			}
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodGet && path == "/users/u1":
			_ = json.NewEncoder(w).Encode(f.user)
		case r.Method == http.MethodPut && path == "/users/u1":
			_ = json.NewDecoder(r.Body).Decode(&f.lastPut)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && path == "/users/u1/credentials":
			_, _ = io.WriteString(w, `[{"id":"otp","type":"otp","createdDate":5},{"id":"c1","type":"password","createdDate":1700000000000}]`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/users/u1/credentials/"):
			f.deleted = append(f.deleted, strings.TrimPrefix(path, "/users/u1/credentials/"))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && path == "/users/profile":
			_, _ = io.WriteString(w, `{"attributes":[{"name":"email"},{"name":"tokamak_sso_alias","permissions":{"view":["admin"],"edit":["admin"]}}]}`)
		case r.Method == http.MethodGet && path == "/users/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return mux
}

func newTestDirectory(t *testing.T) (*Directory, *fakeKeycloak) {
	t.Helper()
	fk := &fakeKeycloak{t: t, user: map[string]any{
		"id": "u1", "email": "ann@example.com", "emailVerified": false, "enabled": true,
		"firstName": "Ann", "requiredActions": []string{"VERIFY_EMAIL", "CONFIGURE_TOTP"},
	}}
	srv := httptest.NewServer(fk.handler())
	t.Cleanup(srv.Close)
	dir, err := New(Config{BaseURL: srv.URL + "/", Realm: "tokamak", LoginClientID: "tokamak-client", ServiceClientID: "tokamak-auth", ServiceClientSecret: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	return dir, fk
}

func TestNewConfig(t *testing.T) {
	if d, err := New(Config{}); d != nil || err != nil {
		t.Fatalf("an unconfigured directory is nil, nil; got %v %v", d, err)
	}
	if _, err := New(Config{BaseURL: "http://kc", Realm: "tokamak", LoginClientID: "c"}); err == nil {
		t.Fatal("the service client is required")
	}
	if _, err := New(Config{BaseURL: "kc:8080", Realm: "tokamak", LoginClientID: "c", ServiceClientID: "s", ServiceClientSecret: "x"}); err == nil {
		t.Fatal("a relative base URL must be refused")
	}
}

func TestPasswordGrantUsesLoginClientAndMapsErrors(t *testing.T) {
	dir, fk := newTestDirectory(t)
	ctx := context.Background()

	tok, err := dir.PasswordGrant(ctx, "ann@example.com", "right", "203.0.113.9")
	if err != nil || tok.RefreshToken != "rt" || !tok.EmailVerified || tok.RefreshExpiresIn != 1800 {
		t.Fatalf("grant: %v %+v", err, tok)
	}
	if fk.lastGrantForm.Get("client_id") != "tokamak-client" || fk.lastGrantForm.Get("client_secret") != "" {
		t.Fatalf("the grant must use the public login client with no secret: %v", fk.lastGrantForm)
	}

	cases := map[string]error{
		"wrong":    passwordauth.ErrInvalidCredentials,
		"disabled": passwordauth.ErrInvalidCredentials,
		"pending":  passwordauth.ErrAccountSetupRequired,
		"noclient": passwordauth.ErrProviderUnavailable,
		"boom":     passwordauth.ErrProviderUnavailable,
	}
	for password, want := range cases {
		if _, err := dir.PasswordGrant(ctx, "ann@example.com", password, ""); !errors.Is(err, want) {
			t.Errorf("%s: want %v, got %v", password, want, err)
		}
	}
}

func TestPasswordGrantUnreachableIsAnOutage(t *testing.T) {
	dir, err := New(Config{BaseURL: "http://127.0.0.1:1", Realm: "tokamak", LoginClientID: "c", ServiceClientID: "s", ServiceClientSecret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dir.PasswordGrant(context.Background(), "a@b.co", "p", ""); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("want ErrProviderUnavailable, got %v", err)
	}
}

func TestAdminCallsCacheServiceTokenAndRetryOnce(t *testing.T) {
	dir, fk := newTestDirectory(t)
	ctx := context.Background()

	u, ok, err := dir.FindUserByEmail(ctx, "ann@example.com")
	if err != nil || !ok || u.ID != "u1" || u.EmailVerified {
		t.Fatalf("find: %v %v %+v", err, ok, u)
	}
	if _, ok, _ := dir.FindUserByEmail(ctx, "nobody@example.com"); ok {
		t.Fatal("unknown address must not be found")
	}
	if got := fk.serviceTokens.Load(); got != 1 {
		t.Fatalf("the service token should be cached, fetched %d times", got)
	}
	fk.rejectNextBear = true
	if _, ok, err := dir.GetUser(ctx, "u1"); err != nil || !ok {
		t.Fatalf("get after revoked token: %v %v", err, ok)
	}
	if got := fk.serviceTokens.Load(); got != 2 {
		t.Fatalf("a 401 should refresh the service token once, fetched %d times", got)
	}
	if _, ok, err := dir.GetUser(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing user: %v %v", err, ok)
	}
}

func TestCreateUser(t *testing.T) {
	dir, _ := newTestDirectory(t)
	ctx := context.Background()
	id, err := dir.CreateUser(ctx, passwordauth.NewUser{Email: "new@example.com", Password: "pw", FirstName: "N"})
	if err != nil || id != "new-id" {
		t.Fatalf("create: %q %v", id, err)
	}
	if _, err := dir.CreateUser(ctx, passwordauth.NewUser{Email: "taken@example.com"}); !errors.Is(err, passwordauth.ErrUserExists) {
		t.Fatalf("conflict: %v", err)
	}
	_, err = dir.CreateUser(ctx, passwordauth.NewUser{Email: "weak@example.com"})
	if msg, ok := passwordauth.IsWeakPassword(err); !ok || !strings.Contains(msg, "minimum length 12") {
		t.Fatalf("policy refusal should pass the realm's message through: %v", err)
	}
}

func TestMarkEmailVerifiedKeepsOtherRequiredActions(t *testing.T) {
	dir, fk := newTestDirectory(t)
	if err := dir.MarkEmailVerified(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	if fk.lastPut["emailVerified"] != true {
		t.Fatalf("emailVerified not set: %v", fk.lastPut)
	}
	actions, _ := fk.lastPut["requiredActions"].([]any)
	if len(actions) != 1 || actions[0] != "CONFIGURE_TOTP" {
		t.Fatalf("only VERIFY_EMAIL should be removed, got %v", actions)
	}
}

func TestPasswordFingerprintReadsPasswordCredential(t *testing.T) {
	dir, _ := newTestDirectory(t)
	fp, err := dir.PasswordFingerprint(context.Background(), "u1")
	if err != nil {
		t.Fatal(err)
	}
	if fp != passwordauth.CredentialFingerprint("c1", 1700000000000) {
		t.Fatalf("fingerprint should come from the password credential, got %q", fp)
	}
}

func TestClearPasswordDeletesOnlyPasswordCredentials(t *testing.T) {
	dir, fk := newTestDirectory(t)
	if err := dir.ClearPassword(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	// The fixture holds an "otp" credential (id "otp") and a "password" one
	// (id "c1"); the authenticator must survive.
	if len(fk.deleted) != 1 || fk.deleted[0] != "c1" {
		t.Fatalf("only the password credential is removed: %v", fk.deleted)
	}
}

func TestHasSecondFactor(t *testing.T) {
	dir, _ := newTestDirectory(t)
	got, err := dir.HasSecondFactor(context.Background(), "u1")
	if err != nil || !got {
		t.Fatalf("the fixture account has an otp credential: %v %v", got, err)
	}
}

func TestUsersCarryTheirRequiredActions(t *testing.T) {
	dir, _ := newTestDirectory(t)
	u, ok, err := dir.GetUser(context.Background(), "u1")
	if err != nil || !ok {
		t.Fatal(err)
	}
	if got := u.PendingActions(); len(got) != 1 || got[0] != "CONFIGURE_TOTP" {
		t.Fatalf("confirming the email is not a pending action, the authenticator is: %v", got)
	}
}

func TestUserAttributeAndProfile(t *testing.T) {
	dir, fk := newTestDirectory(t)
	ctx := context.Background()
	fk.user["attributes"] = map[string][]string{"tokamak_sso_alias": {"tokamak-org-7"}}
	if got, err := dir.UserAttribute(ctx, "u1", "tokamak_sso_alias"); err != nil || len(got) != 1 || got[0] != "tokamak-org-7" {
		t.Fatalf("attribute = %v, %v", got, err)
	}
	if got, err := dir.UserAttribute(ctx, "missing", "tokamak_sso_alias"); err != nil || got != nil {
		t.Fatalf("missing user = %v, %v", got, err)
	}
	attr, err := dir.UserProfileAttribute(ctx, "tokamak_sso_alias")
	if err != nil || attr == nil || len(attr.Permissions.Edit) != 1 || attr.Permissions.Edit[0] != "admin" {
		t.Fatalf("declared attribute = %+v, %v", attr, err)
	}
	if attr, err := dir.UserProfileAttribute(ctx, "undeclared"); err != nil || attr != nil {
		t.Fatalf("undeclared attribute = %+v, %v", attr, err)
	}
}
