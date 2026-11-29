package websearch

import (
	"context"
	"net/http"
	"strings"
	"time"

	domain "tokamak/core/internal/domain/websearch"
)

// Exa is the adapter for Exa (https://docs.exa.ai/reference/search,
// /reference/get-contents):
//
//	POST {base}/search    {"query","type","numResults","includeDomains",...,"contents"}
//	POST {base}/contents  {"urls":[url],"text":{"maxCharacters"}}
//
// Field names are camelCase; the deleted pre-2026-09 client sent snake_case
// and must not be copied. Highlights are always requested so every result has
// a snippet; Exa bundles the contents of the first ten results into the
// search price, which is why an Exa provider's max_results is capped at ten.
type Exa struct {
	http *http.Client
}

// exaSnippetChars bounds the highlight used as a snippet; exaContentChars
// bounds a search result's page text when include_content is set.
const (
	exaSnippetChars = 300
	exaContentChars = 5000
)

type exaContents struct {
	Text       any `json:"text,omitempty"`
	Highlights any `json:"highlights,omitempty"`
}

type exaSearchBody struct {
	Query              string      `json:"query"`
	Type               string      `json:"type,omitempty"`
	NumResults         int         `json:"numResults"`
	IncludeDomains     []string    `json:"includeDomains,omitempty"`
	ExcludeDomains     []string    `json:"excludeDomains,omitempty"`
	StartPublishedDate string      `json:"startPublishedDate,omitempty"`
	EndPublishedDate   string      `json:"endPublishedDate,omitempty"`
	Category           string      `json:"category,omitempty"`
	Contents           exaContents `json:"contents"`
}

type exaResult struct {
	Title         *string  `json:"title"`
	URL           string   `json:"url"`
	PublishedDate *string  `json:"publishedDate"`
	Text          string   `json:"text"`
	Highlights    []string `json:"highlights"`
	Summary       string   `json:"summary"`
}

type exaStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Tag            string `json:"tag"`
		HTTPStatusCode int    `json:"httpStatusCode"`
	} `json:"error"`
}

func exaHeaders(key string) map[string]string { return map[string]string{"x-api-key": key} }

// Search implements domain.Client.
func (e *Exa) Search(ctx context.Context, ep domain.Endpoint, req domain.SearchRequest) (*domain.SearchResponse, error) {
	if err := options(req.ProviderOptions, "category"); err != nil {
		return nil, err
	}
	body := exaSearchBody{
		Query:          req.Query,
		Type:           req.Mode,
		NumResults:     req.MaxResults,
		IncludeDomains: req.IncludeDomains,
		ExcludeDomains: req.ExcludeDomains,
		Contents:       exaContents{Highlights: map[string]int{"maxCharacters": exaSnippetChars}},
	}
	if req.IncludeContent {
		body.Contents.Text = map[string]int{"maxCharacters": exaContentChars}
	}
	if req.PublishedAfter != nil {
		body.StartPublishedDate = req.PublishedAfter.Format(time.RFC3339)
	}
	if req.PublishedBefore != nil {
		body.EndPublishedDate = req.PublishedBefore.Format(time.RFC3339)
	}
	if c, ok, err := stringOption(req.ProviderOptions, "category"); err != nil {
		return nil, err
	} else if ok {
		body.Category = c
	}
	status, raw, err := postJSON(ctx, e.http, searchTimeout, endpoint(ep.BaseURL, "/search"), exaHeaders(ep.APIKey), body)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, classifyStatus(status, raw, false)
	}
	var answer struct {
		Results []exaResult `json:"results"`
	}
	if err := decode(raw, &answer, "Exa"); err != nil {
		return nil, err
	}
	out := &domain.SearchResponse{Results: make([]domain.Result, 0, len(answer.Results))}
	for _, r := range answer.Results {
		if r.URL == "" {
			continue
		}
		res := domain.Result{URL: r.URL}
		if r.Title != nil {
			res.Title = *r.Title
		}
		switch {
		case len(r.Highlights) > 0:
			res.Snippet = truncateRunes(strings.TrimSpace(r.Highlights[0]), exaSnippetChars)
		case r.Summary != "":
			res.Snippet = truncateRunes(r.Summary, exaSnippetChars)
		default:
			res.Snippet = truncateRunes(strings.TrimSpace(r.Text), exaSnippetChars)
		}
		if req.IncludeContent && r.Text != "" {
			c := r.Text
			res.Content = &c
		}
		if r.PublishedDate != nil {
			if t, err := time.Parse(time.RFC3339, *r.PublishedDate); err == nil {
				t = t.UTC()
				res.PublishedAt = &t
			}
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

// Fetch implements domain.Client.
func (e *Exa) Fetch(ctx context.Context, ep domain.Endpoint, req domain.FetchRequest) (*domain.FetchResponse, error) {
	body := map[string]any{
		"urls": []string{req.URL},
		// One character past the limit, so a page that was cut is reported
		// as truncated.
		"text": map[string]int{"maxCharacters": req.MaxCharacters + 1},
	}
	status, raw, err := postJSON(ctx, e.http, fetchTimeout, endpoint(ep.BaseURL, "/contents"), exaHeaders(ep.APIKey), body)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, classifyStatus(status, raw, true)
	}
	var answer struct {
		Results  []exaResult `json:"results"`
		Statuses []exaStatus `json:"statuses"`
	}
	if err := decode(raw, &answer, "Exa"); err != nil {
		return nil, err
	}
	// A 200 can still carry a failed page in statuses[].
	for _, s := range answer.Statuses {
		if s.Status == "error" {
			reason := "the page could not be crawled"
			code := status
			if s.Error != nil {
				if s.Error.Tag != "" {
					reason += " (" + s.Error.Tag + ")"
				}
				if s.Error.HTTPStatusCode > 0 {
					code = s.Error.HTTPStatusCode
				}
			}
			return nil, domain.Errorf(domain.KindFetchFailed, code, "%s", reason)
		}
	}
	if len(answer.Results) == 0 || strings.TrimSpace(answer.Results[0].Text) == "" {
		return nil, domain.Errorf(domain.KindFetchFailed, status, "the page had no readable content")
	}
	r := answer.Results[0]
	content, truncated := clip(r.Text, req.MaxCharacters)
	out := &domain.FetchResponse{URL: req.URL, Content: content, Truncated: truncated}
	if r.Title != nil {
		out.Title = *r.Title
	}
	return out, nil
}
