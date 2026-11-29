package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func keyIDsCtx(query string) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/auth/api-keys"+query, nil)
	return c, rec
}

// TestParseKeyIDsQuery: ?ids= is trimmed, deduplicated and bounded; a value
// that is not a key id, or a list over the cap, is answered 400 by the parser
// itself so the handler never reaches the store.
func TestParseKeyIDsQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	c, rec := keyIDsCtx("")
	ids, ok := parseKeyIDsQuery(c)
	if !ok || len(ids) != 0 || rec.Code != http.StatusOK {
		t.Fatalf("absent ids: ok=%v ids=%v code=%d", ok, ids, rec.Code)
	}

	c, _ = keyIDsCtx("?ids=%20k1%20,k2,,k1,3fa85f64-5717-4562-b3fc-2c963f66afa6")
	ids, ok = parseKeyIDsQuery(c)
	if !ok || len(ids) != 3 || ids[0] != "k1" || ids[1] != "k2" || ids[2] != "3fa85f64-5717-4562-b3fc-2c963f66afa6" {
		t.Fatalf("expected three trimmed, deduplicated ids, got ok=%v %v", ok, ids)
	}

	c, rec = keyIDsCtx("?ids=k1,k2%20or%201%3D1")
	if _, ok = parseKeyIDsQuery(c); ok || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_key_ids") {
		t.Fatalf("a malformed id must be refused with 400 invalid_key_ids, got ok=%v code=%d body=%s", ok, rec.Code, rec.Body.String())
	}

	many := make([]string, 0, maxKeyIDsPerList+1)
	for i := 0; i <= maxKeyIDsPerList; i++ {
		many = append(many, "k"+strings.Repeat("x", 3)+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+string(rune('a'+(i/676)%26)))
	}
	c, rec = keyIDsCtx("?ids=" + strings.Join(many, ","))
	if _, ok = parseKeyIDsQuery(c); ok || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "too_many_key_ids") {
		t.Fatalf("%d ids must be refused with 400 too_many_key_ids, got ok=%v code=%d", len(many), ok, rec.Code)
	}
}
