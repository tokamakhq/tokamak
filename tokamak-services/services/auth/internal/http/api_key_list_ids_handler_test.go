package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// listKeysFakeRepo holds keys for several users so the ownership scoping of
// GET /auth/api-keys can be observed end to end through the handler body.
type listKeysFakeRepo struct {
	httpFakeKeyRepo
	keys []apikey.Key
}

func (r listKeysFakeRepo) ListAPIKeys(_ context.Context, userID int64, includeSystem bool) ([]apikey.Key, error) {
	var out []apikey.Key
	for _, k := range r.keys {
		if k.UserID == userID && (includeSystem || !k.IsSystem) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (r listKeysFakeRepo) ListAPIKeysByIDs(_ context.Context, userID int64, ids []string) ([]apikey.Key, error) {
	want := map[string]struct{}{}
	for _, id := range ids {
		want[id] = struct{}{}
	}
	var out []apikey.Key
	for _, k := range r.keys {
		if _, ok := want[k.ID]; ok && k.UserID == userID {
			out = append(out, k)
		}
	}
	return out, nil
}

// Interface guard: the fake must keep up with the repository contract.
var _ application.APIKeyRepository = listKeysFakeRepo{}
var _ = identity.User{}
var _ = authpostgres.ErrNoCredential

func listKeysIDs(t *testing.T, body []byte) []string {
	t.Helper()
	var payload struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	out := make([]string, 0, len(payload.Items))
	for _, it := range payload.Items {
		out = append(out, it.ID)
	}
	return out
}

// TestListAPIKeysForScopesIDsToTheCaller drives the handler body: ?ids= returns
// only the caller's keys among the named ones (system keys included, another
// user's key and an unknown id silently absent), takes precedence over
// include_system, and a malformed list is refused before the store is asked.
func TestListAPIKeysForScopesIDsToTheCaller(t *testing.T) {
	gin.SetMode(gin.TestMode)
	expires := time.Now().Add(time.Hour)
	repo := listKeysFakeRepo{keys: []apikey.Key{
		{ID: "k1", UserID: 1, Name: "system key", IsSystem: true, ExpiresAt: expires},
		{ID: "k2", UserID: 1, Name: "laptop", ExpiresAt: expires},
		{ID: "k3", UserID: 2, Name: "someone else's", ExpiresAt: expires},
	}}
	svc := application.NewAPIKeyService(repo, application.APIKeyConfig{})

	call := func(query string) (*httptest.ResponseRecorder, []string) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/auth/api-keys"+query, nil)
		listAPIKeysFor(c, svc, 1)
		if rec.Code != http.StatusOK {
			return rec, nil
		}
		return rec, listKeysIDs(t, rec.Body.Bytes())
	}

	// Inventory: system keys only when asked.
	if rec, ids := call(""); rec.Code != http.StatusOK || len(ids) != 1 || ids[0] != "k2" {
		t.Fatalf("plain inventory = %d %v", rec.Code, ids)
	}
	if rec, ids := call("?include_system=true"); rec.Code != http.StatusOK || len(ids) != 2 {
		t.Fatalf("inventory with system keys = %d %v", rec.Code, ids)
	}

	// ids: the caller's named keys only, system included, precedence over
	// include_system=false, another user's key and an unknown id absent.
	rec, ids := call("?ids=k1,k3,k9,k2&include_system=false")
	if rec.Code != http.StatusOK || len(ids) != 2 {
		t.Fatalf("ids lookup = %d %v", rec.Code, ids)
	}
	seen := map[string]bool{ids[0]: true, ids[1]: true}
	if !seen["k1"] || !seen["k2"] || seen["k3"] || seen["k9"] {
		t.Fatalf("ids lookup must return exactly the caller's k1 and k2, got %v", ids)
	}

	// A malformed id never reaches the store.
	if rec, _ := call("?ids=k1,not%20an%20id"); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed ids = %d %s", rec.Code, rec.Body.String())
	}
}
