package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	authpostgres "tokamak/auth/internal/repository/postgres"
)

// A disable refused because it would leave a team without a healthy owner is
// a 409 with the stable code core relays to the People page — not a 500 the outbox would retry forever.
func TestMembershipSyncErrorMapsLastTeamOwnerTo409(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	respondMembershipSyncError(c, fmt.Errorf("sync: %w", authpostgres.ErrMembershipLastTeamOwner))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "last_team_owner" {
		t.Fatalf("code = %v, want last_team_owner", body["code"])
	}
}
