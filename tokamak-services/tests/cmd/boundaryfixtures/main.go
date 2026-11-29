// Command boundaryfixtures provisions the identities and organizations the
// Platform -> Organization boundary suite needs, and prints them as shell
// exports.
//
// Why this exists: the suite's denial cases are the whole point of the wall,
// and they skip loudly when their env knobs are unset. Skipping is the right
// default for a developer running against an arbitrary stack — but in CI it
// meant the wall was never actually exercised, so a regression that reopened
// platform standing at an org surface would go green.
//
// It needs a stack in preview-auth mode (for the platform-admin session) and
// direct Postgres access, because the platform-only operator — a platform
// admin who belongs to no organization — is an identity the product
// deliberately offers no API to create.
//
// Usage:
//
//	eval "$(go run ./cmd/boundaryfixtures)"
//	make test-e2e-boundary
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

// platformOnlyUserID is fixed so re-running is idempotent, and far above any id
// a test stack allocates naturally.
const platformOnlyUserID = 900900

// platformOnlyAddress derives the fixture identity's address from the preview
// admin's domain.
//
// The internal/invited access gate admits internal-domain addresses, and
// anything else only via an approved invite — which core resolves by calling
// auth over a SERVICE TOKEN, and fails closed when it cannot. A stack that has
// not seeded that token therefore refuses every non-internal address with
// "Access restricted to internal and invited users only", which is what
// happened in CI while a locally-seeded stack passed.
//
// Borrowing the preview admin's domain sidesteps that entirely: that identity
// demonstrably clears the gate, or nothing in this suite would run. The gate is
// about product access and is orthogonal to the platform-vs-organization
// boundary under test, so it should not be a variable here.
func platformOnlyAddress() string {
	preview := previewEmail()
	if at := strings.LastIndex(preview, "@"); at > 0 && at < len(preview)-1 {
		return "boundary-platform-only" + preview[at:]
	}
	return "boundary-platform-only@corp.test"
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "boundaryfixtures: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	gateway := envOr("TEST_LLM_API_URL", "http://localhost:8080")
	dsn := envOr("BOUNDARY_FIXTURES_DSN",
		"postgres://tokamak:jan_password@localhost:5432/tokamak?sslmode=disable")
	secret := os.Getenv("JWT_SIGNING_SECRET")
	if strings.TrimSpace(secret) == "" {
		return fmt.Errorf("JWT_SIGNING_SECRET is required to mint the platform-only token")
	}

	adminToken, err := previewLogin(gateway)
	if err != nil {
		return fmt.Errorf("preview login: %w", err)
	}
	// Preview login upserts into AUTH's users table. Core keeps its own, and
	// creating an organization resolves owner_email against core's — so on a
	// fresh database the freshly-logged-in admin is "no user found with that
	// email". /v1/me/bootstrap is the product's own answer: it is what the SPA
	// calls after login, and ensureCoreUser materialises the core row.
	if err := bootstrap(gateway, adminToken); err != nil {
		return fmt.Errorf("bootstrap admin into core: %w", err)
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("ping db: %w", err)
	}

	authSchema := envOr("TOKAMAK_AUTH_DB_SCHEMA", "tokamak_auth")
	coreSchema := envOr("TOKAMAK_CORE_DB_SCHEMA", "llm_api")

	ownedOrg, ownerID, err := ensureOwnedOrg(gateway, adminToken)
	if err != nil {
		return fmt.Errorf("owned org: %w", err)
	}
	orphanOrg, err := ensureOrphanOrg(gateway, adminToken, db, coreSchema)
	if err != nil {
		return fmt.Errorf("orphan org: %w", err)
	}
	if err := ensurePlatformOnlyUser(db, authSchema, coreSchema); err != nil {
		return fmt.Errorf("platform-only user: %w", err)
	}
	// Core writes the roster row synchronously but mirrors the RBAC grant to
	// auth through an ASYNCHRONOUS outbox. Until that lands the owner holds no
	// org-scope standing, so impersonating them yields a session that fails the
	// very check it is supposed to pass. Handing back a fixture that is not
	// ready yet is the tool's bug, not the suite's — so wait for the grant
	// rather than leaving the suite to race it.
	if err := waitForOwnerGrant(db, authSchema, ownedOrg, ownerID); err != nil {
		return fmt.Errorf("owner rbac grant: %w", err)
	}
	version, err := rbacVersion(db, authSchema)
	if err != nil {
		return fmt.Errorf("rbac version: %w", err)
	}
	platformOnly, err := mintToken(secret, platformOnlyUserID, platformOnlyAddress(), version)
	if err != nil {
		return fmt.Errorf("mint platform-only token: %w", err)
	}

	fmt.Printf("export TEST_ACCESS_TOKEN=%q\n", adminToken)
	fmt.Printf("export E2E_PLATFORM_ONLY_TOKEN=%q\n", platformOnly)
	fmt.Printf("export E2E_OWNED_ORG_ID=%d\n", ownedOrg)
	fmt.Printf("export E2E_ORPHAN_ORG_ID=%d\n", orphanOrg)
	return nil
}

// bootstrap materialises the caller in core. Idempotent, and safe on a stack
// with no default organization — auto-enrollment simply has no target there.
func bootstrap(gateway, token string) error {
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(gateway, "/")+"/v1/me/bootstrap", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("bootstrap returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func previewLogin(gateway string) (string, error) {
	resp, err := http.Post(strings.TrimRight(gateway, "/")+"/auth/preview-login",
		"application/json", strings.NewReader("{}"))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("preview-login returned %d: %s (is the stack in preview-auth mode?)",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("preview-login gave no access_token: %s", strings.TrimSpace(string(body)))
	}
	return out.AccessToken, nil
}

// ensureOwnedOrg returns an organization that HAS an owner, creating one if the
// stack has none. The suite impersonates this org's owner, and impersonating
// yourself is refused, so the owner must not be the platform-only operator —
// it is the preview admin, which the platform-only identity never is.
func ensureOwnedOrg(gateway, token string) (int64, int64, error) {
	orgs, err := listOrgs(gateway, token)
	if err != nil {
		return 0, 0, err
	}
	for _, o := range orgs {
		if o.OwnerID != nil && *o.OwnerID > 0 {
			return o.ID, *o.OwnerID, nil
		}
	}
	id, err := createOrg(gateway, token, "E2E Owned", previewEmail())
	if err != nil {
		return 0, 0, err
	}
	// Re-read: the create response carries the owner, but re-reading also
	// proves the org is visible on the surface the suite will query.
	orgs, err = listOrgs(gateway, token)
	if err != nil {
		return 0, 0, err
	}
	for _, o := range orgs {
		if o.ID == id && o.OwnerID != nil {
			return id, *o.OwnerID, nil
		}
	}
	return 0, 0, fmt.Errorf("organization %d was created without an owner", id)
}

// waitForOwnerGrant blocks until the owner's org-scope RBAC assignment appears
// in auth, or gives up with an error naming exactly what never arrived.
func waitForOwnerGrant(db *sql.DB, authSchema string, orgID, ownerID int64) error {
	query := fmt.Sprintf(`
SELECT EXISTS (
  SELECT 1 FROM %s.rbac_assignments
  WHERE principal_kind = 'user' AND principal_id = $1::text
    AND scope_kind = 'org' AND scope_id = $2
)`, authSchema)
	deadline := time.Now().Add(30 * time.Second)
	for {
		var present bool
		if err := db.QueryRow(query, ownerID, orgID).Scan(&present); err != nil {
			return fmt.Errorf("check owner grant: %w", err)
		}
		if present {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(
				"user %d never received an org-scope RBAC grant for organization %d within 30s "+
					"(the core -> auth outbox mirror did not land; is the service token seeded?)",
				ownerID, orgID)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ensureOrphanOrg returns an organization with NO owner, which
// TestImpersonateOwnerRefusesOrphanedOrg needs. There is deliberately no API
// that produces one — POST /v1/admin/organizations requires owner_email
// precisely so an ownerless org cannot be created — so it is made by creating
// a normal org and then clearing its owner directly.
func ensureOrphanOrg(gateway, token string, db *sql.DB, coreSchema string) (int64, error) {
	orgs, err := listOrgs(gateway, token)
	if err != nil {
		return 0, err
	}
	for _, o := range orgs {
		if o.OwnerID == nil || *o.OwnerID == 0 {
			return o.ID, nil
		}
	}
	id, err := createOrg(gateway, token, "E2E Orphan", previewEmail())
	if err != nil {
		return 0, err
	}
	query := fmt.Sprintf("UPDATE %s.organizations SET owner_id = NULL WHERE id = $1", coreSchema)
	if _, err := db.Exec(query, id); err != nil {
		return 0, fmt.Errorf("clear owner: %w", err)
	}
	return id, nil
}

type orgRow struct {
	ID      int64  `json:"id"`
	OwnerID *int64 `json:"owner_id"`
}

func listOrgs(gateway, token string) ([]orgRow, error) {
	req, err := http.NewRequest(http.MethodGet,
		strings.TrimRight(gateway, "/")+"/v1/admin/organizations?include_archived=false", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list organizations returned %d: %s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Data []orgRow `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

func createOrg(gateway, token, name, ownerEmail string) (int64, error) {
	payload, err := json.Marshal(map[string]any{
		"name":        fmt.Sprintf("%s %d", name, time.Now().UnixNano()),
		"owner_email": ownerEmail,
	})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(gateway, "/")+"/v1/admin/organizations", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("create organization returned %d: %s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Data orgRow `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, err
	}
	return out.Data.ID, nil
}

// ensurePlatformOnlyUser mints a platform admin who is a member of NO
// organization — the operator the wall is designed around.
func ensurePlatformOnlyUser(db *sql.DB, authSchema, coreSchema string) error {
	for _, schema := range []string{authSchema, coreSchema} {
		query := fmt.Sprintf(`
INSERT INTO %s.users (id, auth_provider, issuer, subject, username, email, name)
VALUES ($1, 'preview_local', 'preview_local', 'boundary-platform-only', 'boundary-platform-only', $2, 'Boundary Platform Only')
ON CONFLICT (id) DO NOTHING`, schema)
		if _, err := db.Exec(query, platformOnlyUserID, platformOnlyAddress()); err != nil {
			return fmt.Errorf("insert user into %s: %w", schema, err)
		}
	}
	// Platform-scope admin, and nothing at org scope. The suite asserts this
	// identity is refused everywhere org-scoped and served everywhere
	// platform-scoped, so any org grant here would silently void the denials.
	grant := fmt.Sprintf(`
INSERT INTO %s.rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id)
SELECT 'rba_boundary_platform_only', 'user', $1::text, id, 'platform', NULL
FROM %s.rbac_role_definitions
WHERE scope_kind = 'platform' AND name = 'admin'
ON CONFLICT DO NOTHING`, authSchema, authSchema)
	if _, err := db.Exec(grant, platformOnlyUserID); err != nil {
		return fmt.Errorf("grant platform admin: %w", err)
	}
	// The internal/invited access gate admits internal-domain addresses and
	// anyone holding an approved invite. This fixture's address is
	// deliberately on an unroutable domain, so it needs the invite — without
	// it every request answers "Access restricted to internal and invited
	// users only" and the suite's denials pass for the wrong reason.
	invite := fmt.Sprintf(`
INSERT INTO %s.invite_requests (id, email, status, reviewed_at)
VALUES ('inv_boundary_platform_only', $1, 'approved', now())
ON CONFLICT (id) DO UPDATE SET status = 'approved', deleted_at = NULL`, authSchema)
	if _, err := db.Exec(invite, platformOnlyAddress()); err != nil {
		return fmt.Errorf("seed access invite: %w", err)
	}
	clear := fmt.Sprintf("DELETE FROM %s.memberships WHERE user_id = $1", authSchema)
	if _, err := db.Exec(clear, platformOnlyUserID); err != nil {
		return fmt.Errorf("clear memberships: %w", err)
	}
	bump := fmt.Sprintf(
		"UPDATE %s.rbac_meta SET schema_version = schema_version + 1 WHERE id = 1", authSchema)
	if _, err := db.Exec(bump); err != nil {
		return fmt.Errorf("bump rbac version: %w", err)
	}
	return nil
}

func rbacVersion(db *sql.DB, authSchema string) (int64, error) {
	query := fmt.Sprintf(
		"SELECT COALESCE(schema_version, 1) FROM %s.rbac_meta WHERE id = 1", authSchema)
	var v int64
	err := db.QueryRow(query).Scan(&v)
	if err == sql.ErrNoRows {
		return 1, nil
	}
	return v, err
}

// mintToken builds the same HS256 access token the auth service issues. Signed
// with JWT_SIGNING_SECRET, so it is only ever valid against the stack under
// test.
func mintToken(secret string, userID int64, email string, rbacVer int64) (string, error) {
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	now := time.Now().UTC()
	claims := map[string]any{
		"sub":                                fmt.Sprintf("%d", userID),
		"iss":                                envOr("JWT_ISSUER", "tokamak"),
		"iat":                                now.Unix(),
		"exp":                                now.Add(2 * time.Hour).Unix(),
		"jti":                                hex.EncodeToString(jti),
		"email":                              email,
		"roles":                              []string{"admin"},
		"tokamak.principal.type":             "user",
		"tokamak.principal.organization_id":  0,
		"tokamak.rbac_version":               rbacVer,
		"tokamak.token.lightweight":          true,
		"tokamak.token.policy_embedded":      false,
		"tokamak.token.permission_embedded":  false,
		"tokamak.token.organization_claimed": false,
	}
	header, err := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signing))
	return signing + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

func previewEmail() string { return envOr("PREVIEW_AUTH_EMAIL", "dev@tokamak.local") }

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
