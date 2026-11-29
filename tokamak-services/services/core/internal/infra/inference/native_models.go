package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/claudepool"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/utils/httpclients/chat"
)

// NewInferenceProviderWithPool is the production constructor.
func NewInferenceProviderWithPool(cfg *config.Config, pool *claudepool.Service, capacity *trafficlimit.Service) *InferenceProvider {
	ip := NewInferenceProvider(cfg)
	ip.nativePool = pool
	ip.capacity = capacity
	return ip
}

func (ip *InferenceProvider) listNativeModels(ctx context.Context, p *domainmodel.Provider) ([]chat.Model, error) {
	cfg, err := domainmodel.ParseNativeModelsConfig(p)
	if err != nil {
		return nil, err
	}
	if ip.nativePool == nil {
		return nil, fmt.Errorf("native model discovery is unavailable")
	}
	for _, endpoint := range p.GetEndpoints() {
		if !ip.nativePool.AllowsEndpoint(endpoint.URL) {
			return nil, fmt.Errorf("native provider endpoint is not allowlisted")
		}
	}
	if !ip.nativePool.AllowsEndpoint(p.BaseURL) {
		return nil, fmt.Errorf("native provider base URL is not allowlisted")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// No subscription secret is ever attached to the operator's price feed.
	doc, err := fetchNativePrices(ctx, cfg.PricingURL)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(doc.Models))
	for _, entry := range doc.Models {
		ids = append(ids, entry.ID)
	}
	native, err := ip.nativePool.DiscoverSharedModels(ctx, cfg.OrganizationID, p.BaseURL, ids...)
	if err != nil {
		return nil, err
	}
	return domainmodel.PricedNativeModels(native, doc)
}

func fetchNativePrices(ctx context.Context, endpoint string) (domainmodel.NativePriceDocument, error) {
	var doc domainmodel.NativePriceDocument
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return doc, fmt.Errorf("native pricing URL must be credential-free HTTPS")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return doc, fmt.Errorf("invalid native pricing request")
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return doc, fmt.Errorf("native pricing feed is unavailable")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil || resp.StatusCode != http.StatusOK || len(body) >= 2<<20 {
		return doc, fmt.Errorf("native pricing feed failed (HTTP %d)", resp.StatusCode)
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return doc, fmt.Errorf("invalid native pricing feed")
	}
	return doc, nil
}
