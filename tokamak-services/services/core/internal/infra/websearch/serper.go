package websearch

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	domain "tokamak/core/internal/domain/websearch"
)

// Serper is the adapter for Serper's Google results (https://serper.dev):
//
//	POST {base}/search            {"q","num","tbs","gl","hl","location","autocorrect","page"}
//	POST https://scrape.serper.dev {"url","includeMarkdown"} → {"text","markdown","metadata"}
//
// Serper publishes no API reference. The search shape is the one every
// integration uses; the scrape shape is the one Tokamak's earlier client used.
// Serper fetch is therefore off by default on a new provider.
type Serper struct {
	http *http.Client
}

const serperScrapeURL = "https://scrape.serper.dev"

func serperHeaders(key string) map[string]string { return map[string]string{"X-API-KEY": key} }

// serperScrapeEndpoint is Serper's scrape host for the public search host,
// and {base}/scrape for anything else (a proxy in front of Serper).
func serperScrapeEndpoint(base string) string {
	if u, err := url.Parse(base); err == nil && strings.EqualFold(u.Hostname(), "google.serper.dev") {
		return serperScrapeURL
	}
	return endpoint(base, "/scrape")
}

// serperStatus classifies a Serper error: it reports an exhausted balance as
// a 400 {"message":"Not enough credits"}, which is our problem, not the
// caller's.
func serperStatus(status int, raw []byte, fetch bool) *domain.Error {
	if status == http.StatusBadRequest && strings.Contains(strings.ToLower(providerMessage(raw)), "credit") {
		return domain.Errorf(domain.KindUpstream, status, "the provider refused Tokamak's credentials or balance: %s", providerMessage(raw))
	}
	return classifyStatus(status, raw, fetch)
}

// Search implements domain.Client.
func (s *Serper) Search(ctx context.Context, ep domain.Endpoint, req domain.SearchRequest) (*domain.SearchResponse, error) {
	if req.IncludeContent {
		return nil, domain.Errorf(domain.KindInvalidRequest, 0, "include_content is not supported by Serper; fetch the pages with /v1/web_fetch")
	}
	if err := options(req.ProviderOptions, "gl", "hl", "location", "autocorrect", "page"); err != nil {
		return nil, err
	}
	body := map[string]any{
		"q":   strings.TrimSpace(req.Query + siteOperators(req.IncludeDomains, req.ExcludeDomains)),
		"num": req.MaxResults,
	}
	if req.PublishedAfter != nil || req.PublishedBefore != nil {
		// Google's custom date range: cdr:1,cd_min:M/D/YYYY,cd_max:M/D/YYYY.
		tbs := "cdr:1"
		if req.PublishedAfter != nil {
			tbs += ",cd_min:" + req.PublishedAfter.Format("1/2/2006")
		}
		if req.PublishedBefore != nil {
			tbs += ",cd_max:" + req.PublishedBefore.Format("1/2/2006")
		}
		body["tbs"] = tbs
	}
	for _, k := range []string{"gl", "hl", "location"} {
		if v, ok, err := stringOption(req.ProviderOptions, k); err != nil {
			return nil, err
		} else if ok {
			body[k] = v
		}
	}
	if v, ok := req.ProviderOptions["autocorrect"]; ok {
		b, isBool := v.(bool)
		if !isBool {
			return nil, domain.Errorf(domain.KindInvalidRequest, 0, "provider_options.autocorrect must be true or false")
		}
		body["autocorrect"] = b
	}
	if v, ok := req.ProviderOptions["page"]; ok {
		n, isNumber := v.(float64)
		if !isNumber || n < 1 || n > 10 || n != float64(int(n)) {
			return nil, domain.Errorf(domain.KindInvalidRequest, 0, "provider_options.page must be a whole number from 1 to 10")
		}
		body["page"] = int(n)
	}
	status, raw, err := postJSON(ctx, s.http, searchTimeout, endpoint(ep.BaseURL, "/search"), serperHeaders(ep.APIKey), body)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, serperStatus(status, raw, false)
	}
	var answer struct {
		Organic []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
			Date    string `json:"date"`
		} `json:"organic"`
	}
	if err := decode(raw, &answer, "Serper"); err != nil {
		return nil, err
	}
	out := &domain.SearchResponse{Results: make([]domain.Result, 0, len(answer.Organic))}
	for _, r := range answer.Organic {
		if r.Link == "" {
			continue
		}
		res := domain.Result{Title: r.Title, URL: r.Link, Snippet: r.Snippet}
		if t, ok := parseSerperDate(r.Date); ok {
			res.PublishedAt = &t
		}
		if u, err := url.Parse(r.Link); err == nil {
			res.SiteName = strings.TrimPrefix(u.Hostname(), "www.")
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

// parseSerperDate reads Google's absolute dates ("Mar 10, 2026"). Relative
// ones ("3 days ago") are not a publication date and are dropped.
func parseSerperDate(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	for _, layout := range []string{"Jan 2, 2006", "2 Jan 2006", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// Fetch implements domain.Client.
func (s *Serper) Fetch(ctx context.Context, ep domain.Endpoint, req domain.FetchRequest) (*domain.FetchResponse, error) {
	status, raw, err := postJSON(ctx, s.http, fetchTimeout, serperScrapeEndpoint(ep.BaseURL), serperHeaders(ep.APIKey),
		map[string]any{"url": req.URL, "includeMarkdown": true})
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, serperStatus(status, raw, true)
	}
	var answer struct {
		Text     string         `json:"text"`
		Markdown string         `json:"markdown"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := decode(raw, &answer, "Serper"); err != nil {
		return nil, err
	}
	page := answer.Markdown
	if strings.TrimSpace(page) == "" {
		page = answer.Text
	}
	if strings.TrimSpace(page) == "" {
		return nil, domain.Errorf(domain.KindFetchFailed, status, "the page had no readable content")
	}
	content, truncated := clip(page, req.MaxCharacters)
	out := &domain.FetchResponse{URL: req.URL, Content: content, Truncated: truncated}
	for _, k := range []string{"title", "og:title"} {
		if t, ok := answer.Metadata[k].(string); ok && t != "" {
			out.Title = t
			break
		}
	}
	return out, nil
}
