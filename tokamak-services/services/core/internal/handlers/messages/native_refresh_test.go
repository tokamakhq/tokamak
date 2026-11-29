package messages

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/orgcredential"
)

type refreshingResolver struct {
	fakeResolver
	calls  int
	err    error
	enable bool
}

type nativeConfiguredResolver struct{ fakeResolver }

func TestNativeRoutesPreserveBareAndPrefixedAliases(t *testing.T) {
	for _, id := range []string{"claude-opus-test", "anthropic/claude-opus-test", " claude-opus-test "} {
		t.Run(id, func(t *testing.T) {
			r := &nativeConfiguredResolver{fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
				"anthropic/claude-opus-test": {ID: 3, ModelPublicID: "anthropic/claude-opus-test", ProviderOriginalModelID: "claude-opus-test"},
			}}}
			f := &recordingForwarder{}
			h := &MessagesHandler{resolver: r, forwarder: f}
			raw := `{"model":"` + id + `","max_tokens":5,"messages":[]}`
			c, rec := newCtx(raw)
			require.NoError(t, h.CreateMessage(context.Background(), c, 7))
			require.Equal(t, 200, rec.Code)
			require.Equal(t, strings.Replace(raw, `"`+id+`"`, `"claude-opus-test"`, 1), string(f.got.Body))
		})
	}
}

func (r *nativeConfiguredResolver) SelectProviderModelForModelPublicID(_ context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	pm, p, err := r.resolve(id)
	if p != nil {
		p.Metadata = map[string]string{domainmodel.NativeModelsMetadata: "configured"}
	}
	return pm, p, err
}
func (r *nativeConfiguredResolver) SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return r.SelectProviderModelForModelPublicID(ctx, id)
}

func TestNativeRouteNeverSubstitutesHaikuForAnotherClaudeModel(t *testing.T) {
	r := &nativeConfiguredResolver{fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
		"anthropic/claude-opus-test": {ID: 3, ModelPublicID: "anthropic/claude-opus-test", ProviderOriginalModelID: "claude-haiku-test"},
	}}}
	f := &recordingForwarder{}
	h := &MessagesHandler{resolver: r, forwarder: f}
	c, rec := newCtx(`{"model":"claude-opus-test","max_tokens":5}`)
	require.Error(t, h.CreateMessage(context.Background(), c, 7))
	require.Equal(t, 503, rec.Code)
	require.Nil(t, f.got.Provider)
	require.Contains(t, rec.Body.String(), "different model")
}

func (r *refreshingResolver) RefreshNativeModels(context.Context) error {
	r.calls++
	if r.enable {
		r.byModel["anthropic/claude-opus-test"] = &domainmodel.ProviderModel{ID: 3, ModelPublicID: "anthropic/claude-opus-test", ProviderOriginalModelID: "claude-opus-test"}
	}
	return r.err
}

func TestUnknownNativeModelRefreshesOnceWithoutSubstitution(t *testing.T) {
	r := &refreshingResolver{fakeResolver: fakeResolver{byModel: map[string]*domainmodel.ProviderModel{}}, enable: true}
	f := &recordingForwarder{}
	h := &MessagesHandler{resolver: r, forwarder: f}
	raw := `{"model":"claude-opus-test","max_tokens":5,"messages":[]}`
	c, rec := newCtx(raw)
	require.NoError(t, h.CreateMessage(context.Background(), c, 7))
	require.Equal(t, 200, rec.Code)
	require.Equal(t, 1, r.calls)
	require.Equal(t, raw, string(f.got.Body))
}

func TestNativeRefreshOutageAndUnknownStayUnforwarded(t *testing.T) {
	for _, outage := range []bool{false, true} {
		r := &refreshingResolver{fakeResolver: fakeResolver{byModel: map[string]*domainmodel.ProviderModel{}}}
		if outage {
			r.err = errors.New("discovery unavailable")
		}
		f := &recordingForwarder{}
		h := &MessagesHandler{resolver: r, forwarder: f}
		c, rec := newCtx(`{"model":"claude-opus-test","max_tokens":5}`)
		require.Error(t, h.CreateMessage(context.Background(), c, 7))
		if outage {
			require.Equal(t, 503, rec.Code)
		} else {
			require.Equal(t, 404, rec.Code)
		}
		require.Equal(t, 1, r.calls)
		require.Nil(t, f.got.Provider)
	}
}

func TestKnownModelAndNonClaudeMissDoNotRefresh(t *testing.T) {
	for _, id := range []string{"claude-opus-test", "custom/missing"} {
		r := &refreshingResolver{fakeResolver: fakeResolver{byModel: map[string]*domainmodel.ProviderModel{"anthropic/claude-opus-test": {ID: 3, ModelPublicID: "anthropic/claude-opus-test", ProviderOriginalModelID: "claude-opus-test"}}}}
		h := &MessagesHandler{resolver: r, forwarder: &recordingForwarder{}}
		c, _ := newCtx(`{"model":"` + id + `","max_tokens":5}`)
		_ = h.CreateMessage(context.Background(), c, 7)
		require.Zero(t, r.calls)
	}
}

// recordingRouter serves nothing and records what the BYOK lookup was told.
type recordingRouter struct{ asked []orgcredential.RouteRequest }

func (r *recordingRouter) Route(_ context.Context, req orgcredential.RouteRequest) (*orgcredential.Route, error) {
	r.asked = append(r.asked, req)
	return nil, nil
}
func (r *recordingRouter) Observe(context.Context, *orgcredential.Route, int, string) {}
func (r *recordingRouter) PinnedForKind(context.Context, uint, string) bool           { return false }

// The BYOK lookup runs after a not-yet-discovered Claude model is refreshed,
// so it knows Tokamak can serve it: platform_first and fallback depend on
// that. A discovery outage still lets the organization's key have its turn.
func TestNativeRefreshRunsBeforeTheBYOKLookup(t *testing.T) {
	r := &refreshingResolver{fakeResolver: fakeResolver{byModel: map[string]*domainmodel.ProviderModel{}}, enable: true}
	router := &recordingRouter{}
	h := &MessagesHandler{resolver: r, forwarder: &recordingForwarder{}, byok: router}
	c, rec := newCtx(`{"model":"claude-opus-test","max_tokens":5,"messages":[]}`)
	require.NoError(t, h.CreateMessage(context.Background(), c, 7))
	require.Equal(t, 200, rec.Code)
	require.Len(t, router.asked, 1)
	require.True(t, router.asked[0].PlatformRoutable, "the lookup must see the route the refresh found")

	r = &refreshingResolver{fakeResolver: fakeResolver{byModel: map[string]*domainmodel.ProviderModel{}}, err: errors.New("discovery unavailable")}
	router = &recordingRouter{}
	h = &MessagesHandler{resolver: r, forwarder: &recordingForwarder{}, byok: router}
	c, rec = newCtx(`{"model":"claude-opus-test","max_tokens":5}`)
	require.Error(t, h.CreateMessage(context.Background(), c, 7))
	require.Equal(t, 503, rec.Code)
	require.Len(t, router.asked, 1, "the organization's key is asked before the discovery outage answers")
	require.False(t, router.asked[0].PlatformRoutable)
}
