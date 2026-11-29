package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func platformRoleClient(t *testing.T, handler http.HandlerFunc) (*RBACAdminClient, *string) {
	t.Helper()
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.RequestURI()
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return &RBACAdminClient{authServiceURL: srv.URL, authServiceToken: "svc", httpClient: &http.Client{Timeout: 5 * time.Second}}, &seen
}

func TestPlatformRoleHoldersParsesTheCompleteSet(t *testing.T) {
	c, seen := platformRoleClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"user_id":"3","roles":["admin"]},{"user_id":"x","roles":["owner"]}],"complete":true}`))
	})
	got, err := c.PlatformRoleHolders(context.Background(), []string{"owner", "admin"})
	if err != nil {
		t.Fatalf("PlatformRoleHolders: %v", err)
	}
	if !reflect.DeepEqual(got, map[uint][]string{3: {"admin"}}) {
		t.Fatalf("holders = %v", got)
	}
	if *seen != "/api/auth/internal/users/directory/platform-roles?roles=owner%2Cadmin" {
		t.Fatalf("request = %s", *seen)
	}
}

// An auth that does not promise completeness (an older auth answering a
// different route, a proxy page) must not be mistaken for "nobody holds it".
func TestPlatformRoleHoldersRefusesAnIncompleteAnswer(t *testing.T) {
	c, _ := platformRoleClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	if _, err := c.PlatformRoleHolders(context.Background(), nil); err == nil {
		t.Fatal("an answer without complete=true was accepted")
	}
	c, _ = platformRoleClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	if _, err := c.PlatformRoleHolders(context.Background(), nil); err == nil {
		t.Fatal("a 500 was accepted")
	}
}
