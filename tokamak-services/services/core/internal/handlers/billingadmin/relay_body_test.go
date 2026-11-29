package billingadmin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// TestRelayMutationForwardsFieldsByteForByte: the relay owns exactly two
// fields — it requires reason and overwrites on_behalf_of — and every other
// value reaches billing as the operator typed it. A money surface must not
// turn 5.00 into 5 or round an id above 2^53.
func TestRelayMutationForwardsFieldsByteForByte(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"reason":"customer asked","requested_amount":"5.00","exact":5.00,"big":12345678901234567890,"on_behalf_of":"forged@example.com"}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/billing/ops/deposits/d1/refund", bytes.NewReader([]byte(body)))
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com"}})

	var forwarded []byte
	h := &Handler{client: nil}
	// relay() refuses without a client; capture the body the mutation would send
	// by exercising the same shaping the handler does.
	forwarded, status := shapeMutationBody(c, h)
	if status != 0 {
		t.Fatalf("shaping refused with %d: %s", status, rec.Body.String())
	}
	got := map[string]json.RawMessage{}
	if err := json.Unmarshal(forwarded, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["exact"]) != "5.00" || string(got["big"]) != "12345678901234567890" || string(got["requested_amount"]) != `"5.00"` {
		t.Errorf("values re-encoded: %s", forwarded)
	}
	if string(got["on_behalf_of"]) != `"ops@example.com"` {
		t.Errorf("on_behalf_of must name the verified administrator, got %s", got["on_behalf_of"])
	}
	if !strings.Contains(string(got["reason"]), "customer asked") {
		t.Errorf("reason lost: %s", got["reason"])
	}
}

func TestOperatorOfPrefersTheVerifiedPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	if got := operatorOf(c); got != "" {
		t.Errorf("no principal: %q", got)
	}
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, Type: contract.PrincipalUser}})
	if got := operatorOf(c); got != "user:7" {
		t.Errorf("id fallback: %q", got)
	}
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com"}})
	if got := operatorOf(c); got != "ops@example.com" {
		t.Errorf("email first: %q", got)
	}
}
