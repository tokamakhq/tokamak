package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/clisession"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// httpFakeCLIRepo is an in-memory CLISessionRepository for handler tests.
type httpFakeCLIRepo struct {
	sessions map[string]clisession.Session
	nextID   int
}

func (r *httpFakeCLIRepo) CreateCLILoginSession(_ context.Context, in clisession.Session) (clisession.Session, error) {
	r.nextID++
	in.ID = fmt.Sprintf("00000000-0000-0000-0000-%012d", r.nextID)
	in.CreatedAt = time.Now().UTC()
	r.sessions[in.ID] = in
	return in, nil
}

func (r *httpFakeCLIRepo) FindCLILoginSessionByID(_ context.Context, id string) (clisession.Session, bool, error) {
	s, ok := r.sessions[id]
	return s, ok, nil
}

func (r *httpFakeCLIRepo) FindCLILoginSessionByUserCode(_ context.Context, code string) (clisession.Session, bool, error) {
	for _, s := range r.sessions {
		if s.UserCode == code {
			return s, true, nil
		}
	}
	return clisession.Session{}, false, nil
}

func (r *httpFakeCLIRepo) DecideCLILoginSession(_ context.Context, id string, approved bool, userID int64, at time.Time, approval ...clisession.Approval) (bool, error) {
	s, ok := r.sessions[id]
	if !ok || s.Status != clisession.StatusPending {
		return false, nil
	}
	s.Status = clisession.StatusDenied
	if approved {
		s.Status = clisession.StatusApproved
	}
	s.UserID = userID
	if len(approval) > 0 {
		s.OrganizationID = approval[0].OrganizationID
		s.ReplaceKeyID = approval[0].ReplaceKeyID
	}
	r.sessions[id] = s
	return true, nil
}

func (r *httpFakeCLIRepo) ClaimCLILoginSession(_ context.Context, id string, at time.Time) (clisession.Session, bool, error) {
	s, ok := r.sessions[id]
	if !ok || s.Status != clisession.StatusApproved || s.ClaimedAt != nil {
		return clisession.Session{}, false, nil
	}
	s.Status = clisession.StatusClaimed
	s.ClaimedAt = &at
	r.sessions[id] = s
	return s, true, nil
}

func (r *httpFakeCLIRepo) DeleteExpiredCLILoginSessions(context.Context, time.Time) (int64, error) {
	return 0, nil
}

type httpFakeUsers struct{}

func (httpFakeUsers) FindUserByID(_ context.Context, id int64) (identity.User, bool, error) {
	return identity.User{ID: id, Email: "dev@tokamak.local", Name: "Dev"}, true, nil
}

type httpFakeKeyRepo struct{}

func (httpFakeKeyRepo) CreateAPIKey(_ context.Context, key apikey.Key) (apikey.Key, error) {
	key.ID = "key-1"
	return key, nil
}
func (httpFakeKeyRepo) ListAPIKeys(context.Context, int64, bool) ([]apikey.Key, error) {
	return nil, nil
}
func (httpFakeKeyRepo) FindAPIKeyByID(context.Context, string) (apikey.Key, bool, error) {
	return apikey.Key{}, false, nil
}
func (httpFakeKeyRepo) FindActiveSystemAPIKey(context.Context, int64) (apikey.Key, bool, error) {
	return apikey.Key{}, false, nil
}
func (httpFakeKeyRepo) RevokeAPIKey(context.Context, string, time.Time) error { return nil }
func (httpFakeKeyRepo) SetAPIKeyDisabled(context.Context, string, bool) (apikey.Key, bool, error) {
	return apikey.Key{}, false, nil
}
func (httpFakeKeyRepo) HardDeleteAPIKey(context.Context, string) error { return nil }

// A2b: every mint resolves an org binding, so the fake also has to answer the
// org questions. It reports the approving user as a member of one org with a
// mirrored public_id — the "sole org defaults" path — because that is what the
// CLI flow this file exercises will hit in practice.
const (
	httpFakeOrgID      = int64(3)
	httpFakeOrgSubject = "org_00000000000000d1"
)

func (httpFakeKeyRepo) IsOrgMember(_ context.Context, _, orgID int64) (bool, error) {
	return orgID == httpFakeOrgID, nil
}

func (httpFakeKeyRepo) ListUserOrganizations(context.Context, int64) ([]identity.OrganizationMembership, error) {
	return []identity.OrganizationMembership{{ID: httpFakeOrgID, PublicID: httpFakeOrgSubject}}, nil
}

func (httpFakeKeyRepo) ResolveOrgBinding(_ context.Context, orgID int64) (string, error) {
	if orgID == httpFakeOrgID {
		return httpFakeOrgSubject, nil
	}
	return "", authpostgres.ErrOrgSubjectUnresolved
}

func (httpFakeKeyRepo) EnsureLiveProvisioningIntent(context.Context, int64, time.Time) (orgprovisioning.Intent, error) {
	// Unreachable for this fake (the user always has an org) and deliberately
	// an error rather than a plausible-looking intent: if a change ever routes
	// the CLI flow down the zero-org path, the test should fail loudly instead
	// of quietly asserting on a pending key.
	return orgprovisioning.Intent{}, errors.New("unexpected provisioning intent in the CLI login fake")
}

func (httpFakeKeyRepo) BindAPIKey(context.Context, string, int64, string) (apikey.Key, bool, error) {
	return apikey.Key{}, false, nil
}

// The verifying mint is reached only through the ACTIVE-intent shortcut, which
// this flow never takes (the user always has an org, so resolveBinding answers
// from the membership list). An error rather than a plausible key for the same
// reason EnsureLiveProvisioningIntent returns one: if a change ever routes the
// CLI flow through here, the test must fail loudly rather than quietly assert on
// a key minted by a path it was not meant to exercise.
func (httpFakeKeyRepo) CreateAPIKeyVerifyingOwnerView(context.Context, apikey.Key) (apikey.Key, error) {
	return apikey.Key{}, errors.New("unexpected owner-view-verifying mint in the CLI login fake")
}

func newCLILoginTestService() (*application.CLILoginService, *httpFakeCLIRepo) {
	repo := &httpFakeCLIRepo{sessions: map[string]clisession.Session{}}
	keys := application.NewAPIKeyService(httpFakeKeyRepo{}, application.APIKeyConfig{})
	svc := application.NewCLILoginService(repo, httpFakeUsers{}, keys, application.CLILoginConfig{TTL: time.Minute})
	return svc, repo
}

func cliDispatchCtx(method, path, body string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	// Distinct RemoteAddr per test run keeps the package-level create rate
	// limiter from tripping across cases.
	req.RemoteAddr = fmt.Sprintf("10.0.%d.%d:1234", time.Now().UnixNano()%250, time.Now().UnixNano()/250%250)
	c.Request = req
	return c, rec
}

const testCLIVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk_padding43"

func testCLIChallenge() string {
	sum := sha256.Sum256([]byte(testCLIVerifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestHandleCLILoginRoutes_Dispatch(t *testing.T) {
	svc, _ := newCLILoginTestService()
	authz := newAuthorizer("", false, nil)

	for _, tc := range []struct {
		name        string
		method      string
		path        string
		wantHandled bool
	}{
		{"create", http.MethodPost, "/auth/cli/sessions", true},
		{"create api prefix", http.MethodPost, "/api/auth/cli/sessions", true},
		{"lookup", http.MethodGet, "/auth/cli/sessions/lookup", true},
		{"approve", http.MethodPost, "/auth/cli/sessions/approve", true},
		{"token", http.MethodPost, "/auth/cli/sessions/token", true},
		{"create wrong method", http.MethodGet, "/auth/cli/sessions", false},
		{"unknown path", http.MethodPost, "/auth/cli/nope", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := cliDispatchCtx(tc.method, tc.path, "{}")
			if got := handleCLILoginRoutes(c, authz, svc); got != tc.wantHandled {
				t.Fatalf("handleCLILoginRoutes(%s %s) = %v, want %v", tc.method, tc.path, got, tc.wantHandled)
			}
		})
	}

	t.Run("nil service falls through", func(t *testing.T) {
		c, _ := cliDispatchCtx(http.MethodPost, "/auth/cli/sessions", "{}")
		if handleCLILoginRoutes(c, authz, nil) {
			t.Fatal("nil service should not handle")
		}
	})
}

func TestCreateCLISessionValidatesChallenge(t *testing.T) {
	svc, _ := newCLILoginTestService()
	authz := newAuthorizer("", false, nil)

	c, rec := cliDispatchCtx(http.MethodPost, "/auth/cli/sessions", `{"code_challenge":"short"}`)
	handleCLILoginRoutes(c, authz, svc)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad challenge status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestCreateThenClaimOverHTTP(t *testing.T) {
	svc, repo := newCLILoginTestService()
	authz := newAuthorizer("", false, nil)

	body := fmt.Sprintf(`{"code_challenge":%q,"client_name":"laptop"}`, testCLIChallenge())
	c, rec := cliDispatchCtx(http.MethodPost, "/auth/cli/sessions", body)
	handleCLILoginRoutes(c, authz, svc)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		SessionID string `json:"session_id"`
		UserCode  string `json:"user_code"`
		ExpiresIn int    `json:"expires_in"`
		Interval  int    `json:"interval"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if created.SessionID == "" || len(created.UserCode) != 9 || !strings.Contains(created.UserCode, "-") {
		t.Fatalf("create payload = %+v", created)
	}
	if created.ExpiresIn <= 0 || created.Interval <= 0 {
		t.Fatalf("create payload timing = %+v", created)
	}

	// Poll while pending.
	pollBody := fmt.Sprintf(`{"session_id":%q,"code_verifier":%q}`, created.SessionID, testCLIVerifier)
	c, rec = cliDispatchCtx(http.MethodPost, "/auth/cli/sessions/token", pollBody)
	handleCLILoginRoutes(c, authz, svc)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pending"`) {
		t.Fatalf("pending poll = %d %s", rec.Code, rec.Body.String())
	}

	// Approve directly via the repo (the approve handler needs a store-backed
	// identity; its auth rejection is covered below).
	sess := repo.sessions[created.SessionID]
	sess.Status = clisession.StatusApproved
	sess.UserID = 7
	sess.OrganizationID = httpFakeOrgID
	repo.sessions[created.SessionID] = sess

	c, rec = cliDispatchCtx(http.MethodPost, "/auth/cli/sessions/token", pollBody)
	handleCLILoginRoutes(c, authz, svc)
	if rec.Code != http.StatusOK {
		t.Fatalf("approved poll status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var claim struct {
		Status string `json:"status"`
		APIKey struct {
			Key string `json:"key"`
		} `json:"api_key"`
		User struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &claim); err != nil {
		t.Fatalf("decode claim: %v", err)
	}
	if claim.Status != "approved" || !strings.HasPrefix(claim.APIKey.Key, "sk_live_") || claim.User.ID != "7" {
		t.Fatalf("claim payload = %+v", claim)
	}

	// Burned after one claim.
	c, rec = cliDispatchCtx(http.MethodPost, "/auth/cli/sessions/token", pollBody)
	handleCLILoginRoutes(c, authz, svc)
	if !strings.Contains(rec.Body.String(), `"expired"`) {
		t.Fatalf("second claim = %s, want expired", rec.Body.String())
	}
}

func TestClaimValidation(t *testing.T) {
	svc, _ := newCLILoginTestService()
	authz := newAuthorizer("", false, nil)

	for name, body := range map[string]string{
		"bad session id": fmt.Sprintf(`{"session_id":"nope","code_verifier":%q}`, testCLIVerifier),
		"bad verifier":   `{"session_id":"00000000-0000-0000-0000-000000000001","code_verifier":"tiny"}`,
		"not json":       `{{`,
	} {
		t.Run(name, func(t *testing.T) {
			c, rec := cliDispatchCtx(http.MethodPost, "/auth/cli/sessions/token", body)
			handleCLILoginRoutes(c, authz, svc)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("wrong verifier is 401 and does not burn", func(t *testing.T) {
		created, err := svc.Create(context.Background(), testCLIChallenge(), "")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		wrong := strings.Repeat("y", 43)
		body := fmt.Sprintf(`{"session_id":%q,"code_verifier":%q}`, created.ID, wrong)
		c, rec := cliDispatchCtx(http.MethodPost, "/auth/cli/sessions/token", body)
		handleCLILoginRoutes(c, authz, svc)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestLookupAndApproveRequireAuth(t *testing.T) {
	svc, _ := newCLILoginTestService()
	// No store behind the authorizer: currentUser always declines, which is
	// exactly the unauthenticated-browser case.
	authz := newAuthorizer("", false, nil)

	c, rec := cliDispatchCtx(http.MethodGet, "/auth/cli/sessions/lookup?user_code=ABCD2345", "")
	handleCLILoginRoutes(c, authz, svc)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("lookup status = %d, want 401", rec.Code)
	}

	c, rec = cliDispatchCtx(http.MethodPost, "/auth/cli/sessions/approve", `{"user_code":"ABCD2345","approve":true}`)
	handleCLILoginRoutes(c, authz, svc)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("approve status = %d, want 401", rec.Code)
	}
}

func TestCLICreateRateLimiter(t *testing.T) {
	limiter := newRateLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !limiter.allow("1.2.3.4") {
			t.Fatalf("request %d unexpectedly limited", i)
		}
	}
	if limiter.allow("1.2.3.4") {
		t.Fatal("fourth request should be limited")
	}
	if !limiter.allow("5.6.7.8") {
		t.Fatal("other key should be unaffected")
	}
}

func (httpFakeKeyRepo) ListAPIKeysByIDs(context.Context, int64, []string) ([]apikey.Key, error) {
	return nil, nil
}
