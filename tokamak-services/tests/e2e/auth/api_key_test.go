package auth_test

import (
	"net/http"
	"testing"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
)

// TestAPIKeyLifecycle creates an API key, lists it, then revokes it.
// Verifies the gateway routes /api/auth/* to the auth service correctly.
func TestAPIKeyLifecycle(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	name := testclient.TestRunID + "lifecycle"
	resp, body := testclient.Post(t, "/api/auth/api-keys", map[string]any{
		"name":               name,
		"expires_in_seconds": 3600,
	})
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("create api key: want 200/201, got %d body=%s", resp.StatusCode, string(body))
	}
	doc := testclient.ParseJSON(t, body)
	key, _ := doc["key"].(map[string]any)
	id, _ := key["id"].(string)
	if id == "" {
		// Some deployments flatten the response — accept top-level id
		// as a fallback.
		id, _ = doc["id"].(string)
	}
	if id == "" {
		t.Fatalf("create api key: response missing id, body=%s", string(body))
	}
	testclient.TrackForCleanup(http.MethodDelete, "/api/auth/api-keys/"+id)

	listResp, listBody := testclient.Get(t, "/api/auth/api-keys")
	testclient.RequireStatus(t, listResp, http.StatusOK, listBody)
	// The created key MUST appear in the principal's list.
	if !contains(string(listBody), id) {
		t.Fatalf("expected listed keys to include %s, got %s", id, string(listBody))
	}
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
