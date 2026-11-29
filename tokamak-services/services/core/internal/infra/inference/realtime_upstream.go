package inference

import (
	"context"
	"io"
	"net/http"
	"strings"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/sessionrouting"
)

// RealtimeUpstream is what a realtime session needs to reach its provider: the
// HTTP base URL (the WebSocket URL is the same with the scheme switched) and
// the header that authenticates the provider's own key. The key never leaves
// core; the handler puts the header on its upstream dial only.
type RealtimeUpstream struct {
	BaseURL string
	Header  http.Header
}

// ResolveRealtimeUpstream picks the provider's endpoint and resolves its key,
// the same two steps ForwardPassthrough takes for an HTTP forward.
func (ip *InferenceProvider) ResolveRealtimeUpstream(ctx context.Context, provider *domainmodel.Provider) (RealtimeUpstream, error) {
	if provider == nil {
		return RealtimeUpstream{}, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation,
			"realtime requires a provider", nil, "7c2e9b41-3d6a-4f8e-9b17-2a5c8d4e6f10")
	}
	base := provider.BaseURL
	selected, release, err := ip.pickEndpoint(provider.PublicID, provider.GetEndpoints(), sessionrouting.Key{})
	if release != nil {
		release()
	}
	if err == nil && selected != "" {
		base = selected
	}
	if strings.TrimSpace(base) == "" {
		return RealtimeUpstream{}, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation,
			"provider has no endpoints configured", nil, "8d3f0c52-4e7b-4a9f-8c28-3b6d9e5f7a21")
	}
	apiKey, err := ip.providerAPIKeyClient.ResolveAPIKey(ctx, provider.EncryptedAPIKey, provider.PublicID)
	if err != nil {
		return RealtimeUpstream{}, platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to resolve provider API key")
	}
	h := http.Header{}
	applyProviderAuth(h, provider, credentialsource.ProviderKey(apiKey))
	return RealtimeUpstream{BaseURL: strings.TrimRight(base, "/"), Header: h}, nil
}

// ChainFilters runs first, then second, on an answer. Either may be nil.
func ChainFilters(first, second ResponseFilter) ResponseFilter {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	}
	return chainedFilter{first: first, second: second}
}

type chainedFilter struct{ first, second ResponseFilter }

func (f chainedFilter) Body(status int, body []byte) (int, []byte) {
	status, body = f.first.Body(status, body)
	return f.second.Body(status, body)
}

func (f chainedFilter) Stream(dst io.Writer) io.WriteCloser {
	inner := f.second.Stream(dst)
	return chainedStream{outer: f.first.Stream(inner), inner: inner}
}

func (f chainedFilter) Unfilterable() (int, []byte, bool) { return f.second.Unfilterable() }

// ContentType is the first filter's, when it declares one.
func (f chainedFilter) ContentType() string {
	if t, ok := f.first.(interface{ ContentType() string }); ok {
		return t.ContentType()
	}
	return ""
}

type chainedStream struct{ outer, inner io.WriteCloser }

func (s chainedStream) Write(p []byte) (int, error) { return s.outer.Write(p) }

func (s chainedStream) Close() error {
	err := s.outer.Close()
	if innerErr := s.inner.Close(); err == nil {
		err = innerErr
	}
	return err
}
