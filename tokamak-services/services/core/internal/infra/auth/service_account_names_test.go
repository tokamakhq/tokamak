package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServicePrincipalNamesClient(t *testing.T) {
	fake := newFakeRBACAuth()
	path := "/api/auth/internal/users/service-principal-names"
	fake.handle(http.MethodGet, path, http.StatusOK, map[string]any{"data": []map[string]any{{"user_id": 42, "name": "review-bot"}}})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)
	names, err := client.ServicePrincipalNames(context.Background(), 41)
	require.NoError(t, err)
	require.Len(t, names, 1)
	require.Equal(t, uint(42), names[0].UserID)
	require.Equal(t, "review-bot", names[0].Name)
	request, ok := fake.lastRequestTo(http.MethodGet, path)
	require.True(t, ok)
	require.Equal(t, "41", request.Query["after"])
	fake.handle(http.MethodGet, path, http.StatusServiceUnavailable, nil)
	_, err = client.ServicePrincipalNames(context.Background(), 0)
	require.Error(t, err)
}
