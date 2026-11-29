package infrastructure

import (
	domainmodel "tokamak/core/internal/domain/model"
	domainwebsearch "tokamak/core/internal/domain/websearch"
	infrawebsearch "tokamak/core/internal/infra/websearch"
)

// ProvideWebSearchService wires POST /v1/web_search and /v1/web_fetch: the
// providers are the console's web search provider rows (provider service),
// served by one adapter per kind.
func ProvideWebSearchService(providers *domainmodel.ProviderService) *domainwebsearch.Service {
	return domainwebsearch.NewService(providers, infrawebsearch.NewRegistry())
}

// ProvideWebFetchHostGuard is the DNS check a fetch URL's host must pass.
func ProvideWebFetchHostGuard() domainwebsearch.HostGuard {
	return infrawebsearch.NewHostGuard()
}
