package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/servicetoken"
)

// rejectingServiceTokenRepo is the smallest ServiceTokenRepository that lets
// requireServiceToken run for real: every credential is unknown unless the
// test names one, and the one it names carries the audience the test chose.
type rejectingServiceTokenRepo struct {
	accept   string
	audience string
}

func (r rejectingServiceTokenRepo) CreateServiceToken(context.Context, servicetoken.Token, string) (servicetoken.Token, error) {
	return servicetoken.Token{}, servicetoken.ErrNotFound
}
func (r rejectingServiceTokenRepo) ListServiceTokens(context.Context, string, string) ([]servicetoken.Token, error) {
	return nil, nil
}
func (r rejectingServiceTokenRepo) RevokeServiceToken(context.Context, string, time.Time) error {
	return servicetoken.ErrNotFound
}
func (r rejectingServiceTokenRepo) ValidateServiceToken(_ context.Context, raw string) (servicetoken.Token, error) {
	if r.accept != "" && raw == r.accept {
		return servicetoken.Token{ID: "st-1", ServiceName: "core", Audience: r.audience, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return servicetoken.Token{}, servicetoken.ErrNotFound
}

func ensureIntentRequestWith(t *testing.T, authorization string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/internal/org-provisioning-intents",
		strings.NewReader(`{"owner_user_id": 42}`))
	c.Request.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		c.Request.Header.Set("Authorization", authorization)
	}
	return c, rec
}

// TestEnsureProvisioningIntentRequiresAServiceToken: POST "" on the intents
// route is the one shape a caller can drive with nothing but a user id in the
// body, and the intent it creates is what mints that user a personal org. The
// service-token gate is therefore the whole of its authentication, and this
// pins that the gate sits in front of the handler — a well-formed body with a
// missing, unknown or wrong-audience credential must be refused before the
// body is read.
//
// The provisioning service is passed as nil on purpose: a request that gets
// past the gate answers 503 "unavailable" rather than 401/403, so any status
// other than the refusal is proof the gate was bypassed.
func TestEnsureProvisioningIntentRequiresAServiceToken(t *testing.T) {
	tokens := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: orgBindingAudience})
	wrongAudience := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: "tokamak-billing"})

	for _, tc := range []struct {
		name          string
		authorization string
		tokens        *application.ServiceTokenService
		wantStatus    int
	}{
		{"missing token", "", tokens, http.StatusUnauthorized},
		{"non-bearer scheme", "Basic c3RfZ29vZA==", tokens, http.StatusUnauthorized},
		{"unknown token", "Bearer st_forged", tokens, http.StatusUnauthorized},
		{"wrong audience", "Bearer st_good", wrongAudience, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := ensureIntentRequestWith(t, tc.authorization)
			if handled := handleProvisioningIntentRoutes(c, nil, tc.tokens); !handled {
				t.Fatal("the route must claim the request rather than fall through")
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	// And the control: the accepted credential reaches the handler, which is
	// what turns the nil service into 503 — proving the refusals above came
	// from the gate and not from the missing service.
	c, rec := ensureIntentRequestWith(t, "Bearer st_good")
	if handled := handleProvisioningIntentRoutes(c, nil, tokens); !handled {
		t.Fatal("the route must claim the request")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a valid token got status %d, want 503 from the nil provisioning service; body %s", rec.Code, rec.Body.String())
	}
}

// TestEnsureProvisioningIntentRejectsAMissingOwner pins the one validation
// the handler itself performs on the body. Behind a service token there is
// no caller identity to match owner_user_id against — only core holds the
// token — so the handler's own check is the shape (a positive id) and the
// rest is the service's zero-org rule and the intents table's FK to users.
func TestEnsureProvisioningIntentRejectsAMissingOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{`{}`, `{"owner_user_id": 0}`, `{"owner_user_id": -4}`, `{"owner_user_id": "42"}`, `not json`} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/internal/org-provisioning-intents", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		// The body is validated before the service is consulted, so a zero
		// service is never reached on these inputs.
		handleEnsureProvisioningIntent(c, &application.OrgProvisioningService{})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, rec.Code)
		}
	}
}
