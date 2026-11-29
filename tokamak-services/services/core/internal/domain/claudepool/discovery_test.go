package claudepool

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type discoveryValidator struct {
	tokens []string
	fail   bool
}

func (v *discoveryValidator) Validate(context.Context, string) (ValidationResult, error) {
	return ValidationResult{}, nil
}
func (v *discoveryValidator) ListModels(_ context.Context, _ string, token string, _ ...string) ([]NativeModel, error) {
	v.tokens = append(v.tokens, token)
	if v.fail {
		return nil, errors.New("unavailable")
	}
	return []NativeModel{{ID: "claude-opus-test"}}, nil
}
func TestDiscoveryNeverUsesPrivatePausedOrOtherOrganizationCredentials(t *testing.T) {
	private := active(1, "private")
	private.Shared = false
	paused := active(2, "paused")
	paused.Shared = true
	paused.Status = StatusPaused
	shared := active(3, "shared")
	shared.Shared = true
	r := &fakeRepo{settings: &OrgSettings{Enabled: true}, rows: []Credential{private, paused, shared}}
	s := newSvc(r, plainCipher{})
	v := &discoveryValidator{}
	s.validator = v
	models, err := s.DiscoverSharedModels(context.Background(), 7, "https://api.anthropic.com/v1")
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, []string{"shared"}, v.tokens)
	_, err = s.DiscoverSharedModels(context.Background(), 7, "https://evil.example/v1")
	require.Error(t, err)
	require.Len(t, v.tokens, 1)
	r.settings.Enabled = false
	_, err = s.DiscoverSharedModels(context.Background(), 7, "https://api.anthropic.com/v1")
	require.Error(t, err)
	require.Len(t, v.tokens, 1)
}

func TestSDKIdentityRemainsExactAndDoesNotRewrite(t *testing.T) {
	require.True(t, (RequestShape{FirstSystemBlock: ClaudeAgentSDKIdentity}).HasIdentityBlock())
	require.False(t, (RequestShape{FirstSystemBlock: " " + ClaudeAgentSDKIdentity}).HasIdentityBlock())
	r := &fakeRepo{settings: &OrgSettings{Enabled: true}, rows: []Credential{active(1, "token")}}
	s := newSvc(r, plainCipher{})
	sess := s.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: RequestShape{Model: "claude-opus-test", FirstSystemBlock: ClaudeAgentSDKIdentity}})
	require.NotNil(t, sess)
	require.True(t, sess.Credential().IsPool())
}
