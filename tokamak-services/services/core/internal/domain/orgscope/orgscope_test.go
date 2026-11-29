package orgscope

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// ctxWithOrg returns a context.Context carrying a gateway AuthorizedRequest
// for the given org, mirroring how the gateway populates the request context.
func ctxWithOrg(orgID int64) context.Context {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/", nil)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 1, OrgID: orgID},
	})
	return c.Request.Context()
}

func TestOrgID(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		org, ok := OrgID(ctxWithOrg(7))
		if !ok || org != 7 {
			t.Fatalf("want (7,true), got (%d,%v)", org, ok)
		}
	})

	t.Run("absent without AuthorizedRequest", func(t *testing.T) {
		org, ok := OrgID(context.Background())
		if ok || org != 0 {
			t.Fatalf("want (0,false), got (%d,%v)", org, ok)
		}
	})

	t.Run("zero org treated as absent", func(t *testing.T) {
		// A system/background request resolves to org 0; the filter must be
		// skipped (false) rather than matching organization_id = 0.
		org, ok := OrgID(ctxWithOrg(0))
		if ok || org != 0 {
			t.Fatalf("want (0,false) for zero org, got (%d,%v)", org, ok)
		}
	})

	t.Run("WithoutOrgScope wins even on an org-scoped context", func(t *testing.T) {
		org, ok := OrgID(WithoutOrgScope(ctxWithOrg(7)))
		if ok || org != 0 {
			t.Fatalf("want (0,false) when WithoutOrgScope marked ctx, got (%d,%v)", org, ok)
		}
	})
}

func TestWithOrgID(t *testing.T) {
	t.Run("pins the org on a background context", func(t *testing.T) {
		// The background dispatcher case: no AuthorizedRequest, the
		// dispatch's owning org is pinned explicitly so fail-closed per-org
		// reads still resolve.
		org, ok := OrgID(WithOrgID(context.Background(), 5))
		if !ok || org != 5 {
			t.Fatalf("want (5,true), got (%d,%v)", org, ok)
		}
	})

	t.Run("authorized request org wins over the pin", func(t *testing.T) {
		org, ok := OrgID(WithOrgID(ctxWithOrg(7), 5))
		if !ok || org != 7 {
			t.Fatalf("want (7,true), got (%d,%v)", org, ok)
		}
	})

	t.Run("pin fills in when the request has no org", func(t *testing.T) {
		org, ok := OrgID(WithOrgID(ctxWithOrg(0), 5))
		if !ok || org != 5 {
			t.Fatalf("want (5,true), got (%d,%v)", org, ok)
		}
	})

	t.Run("non-positive pin is a no-op", func(t *testing.T) {
		if got := WithOrgID(context.Background(), 0); got != context.Background() {
			t.Fatal("expected the same context back for a zero org pin")
		}
		org, ok := OrgID(WithOrgID(context.Background(), -3))
		if ok || org != 0 {
			t.Fatalf("want (0,false) for negative pin, got (%d,%v)", org, ok)
		}
	})
}
