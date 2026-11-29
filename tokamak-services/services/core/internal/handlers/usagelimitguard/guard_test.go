package usagelimitguard

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagelimits"
)

func TestResolveSubjectUsesPrincipalOrgNotClientHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	// A client-supplied header must never attribute usage:
	// usagelimits.ResolveSubject applies the explicit org without a
	// membership check, so honoring the header would let a caller charge an
	// arbitrary organization's quota.
	c.Request.Header.Set("X-Tokamak-Organization-ID", "999")
	c.Request.Header.Set("X-Tokamak-Team-ID", "999")

	svc := &usagelimits.Service{}
	subject := ResolveSubject(context.Background(), c, svc, 7)
	if subject.OrganizationID != nil {
		t.Fatalf("client header must not attribute an org, got %d", *subject.OrganizationID)
	}
	if subject.UserID != 7 {
		t.Fatalf("user id lost: %d", subject.UserID)
	}

	// The org resolved by the auth middleware (principal attributes) applies.
	c.Set("organization_id", uint(42))
	subject = ResolveSubject(context.Background(), c, svc, 7)
	if subject.OrganizationID == nil || *subject.OrganizationID != 42 {
		t.Fatalf("principal org not applied: %+v", subject.OrganizationID)
	}
}

func TestResolveSubjectCarriesOnlySignedTeam(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions?team_id=999", nil)
	c.Set("organization_id", uint(7))
	ctx := contract.ContextWithAuthorizedRequest(c.Request.Context(), contract.AuthorizedRequest{Principal: contract.Principal{ID: 4, OrgID: 7, TeamID: 9}})
	c.Request = c.Request.WithContext(ctx)
	subject := ResolveSubject(ctx, c, &usagelimits.Service{}, 4)
	if subject.TeamID == nil || *subject.TeamID != 9 {
		t.Fatalf("signed team lost: %+v", subject)
	}
}
