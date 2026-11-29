package websearch

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	domain "tokamak/core/internal/domain/websearch"
)

// DeepSeek is the adapter for DeepSeek's Search and Fetch APIs
// (https://api-docs.deepseek.com/api/search, /api/fetch):
//
//	POST {base}/v1/tools/search  {"query","count","need_content","ori_question"}
//	POST {base}/v1/tools/fetch   {"url"} → {"title","content"} (Markdown)
//
// Filters are search operators inside the query (site:, -site:, after:,
// before:), and the whole query is limited to 128 characters.
type DeepSeek struct {
	http *http.Client
}

const deepSeekMaxQuery = 128

type deepSeekSearchBody struct {
	Query       string  `json:"query"`
	Count       int     `json:"count"`
	NeedContent bool    `json:"need_content"`
	OriQuestion *string `json:"ori_question,omitempty"`
}

type deepSeekSearchAnswer struct {
	Results []struct {
		Title    string  `json:"title"`
		URL      string  `json:"url"`
		Snippet  string  `json:"snippet"`
		Summary  string  `json:"summary"`
		Content  string  `json:"content"`
		SiteName *string `json:"site_name"`
		Date     *string `json:"date"`
	} `json:"results"`
}

// deepSeekBase drops a trailing /v1 an operator may have pasted, so the
// paths below are never doubled.
func deepSeekBase(base string) string {
	return strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1")
}

// Search implements domain.Client.
func (d *DeepSeek) Search(ctx context.Context, ep domain.Endpoint, req domain.SearchRequest) (*domain.SearchResponse, error) {
	if err := options(req.ProviderOptions, "ori_question"); err != nil {
		return nil, err
	}
	query := req.Query + siteOperators(req.IncludeDomains, req.ExcludeDomains)
	if req.PublishedAfter != nil {
		query += " after:" + req.PublishedAfter.Format("2006-01-02")
	}
	if req.PublishedBefore != nil {
		query += " before:" + req.PublishedBefore.Format("2006-01-02")
	}
	query = strings.TrimSpace(query)
	if n := utf8.RuneCountInString(query); n > deepSeekMaxQuery {
		return nil, domain.Errorf(domain.KindInvalidRequest, 0,
			"DeepSeek accepts queries of at most %d characters including filters; this one is %d", deepSeekMaxQuery, n)
	}
	body := deepSeekSearchBody{Query: query, Count: req.MaxResults, NeedContent: req.IncludeContent}
	if q, ok, err := stringOption(req.ProviderOptions, "ori_question"); err != nil {
		return nil, err
	} else if ok {
		q = truncateRunes(strings.TrimSpace(q), deepSeekMaxQuery)
		body.OriQuestion = &q
	}
	status, raw, err := postJSON(ctx, d.http, searchTimeout, endpoint(deepSeekBase(ep.BaseURL), "/v1/tools/search"),
		map[string]string{"Authorization": "Bearer " + ep.APIKey}, body)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, classifyStatus(status, raw, false)
	}
	var answer deepSeekSearchAnswer
	if err := decode(raw, &answer, "DeepSeek"); err != nil {
		return nil, err
	}
	out := &domain.SearchResponse{Results: make([]domain.Result, 0, len(answer.Results))}
	for _, r := range answer.Results {
		if r.URL == "" {
			continue
		}
		res := domain.Result{Title: r.Title, URL: r.URL, Snippet: r.Snippet}
		if res.Snippet == "" {
			res.Snippet = truncateRunes(r.Summary, 300)
		}
		if req.IncludeContent && r.Content != "" {
			c := r.Content
			res.Content = &c
		}
		if r.SiteName != nil {
			res.SiteName = *r.SiteName
		}
		if r.Date != nil {
			if t, err := time.Parse(time.RFC3339, *r.Date); err == nil {
				t = t.UTC()
				res.PublishedAt = &t
			}
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

// Fetch implements domain.Client.
func (d *DeepSeek) Fetch(ctx context.Context, ep domain.Endpoint, req domain.FetchRequest) (*domain.FetchResponse, error) {
	status, raw, err := postJSON(ctx, d.http, fetchTimeout, endpoint(deepSeekBase(ep.BaseURL), "/v1/tools/fetch"),
		map[string]string{"Authorization": "Bearer " + ep.APIKey}, map[string]string{"url": req.URL})
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, classifyStatus(status, raw, true)
	}
	var answer struct {
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if err := decode(raw, &answer, "DeepSeek"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(answer.Content) == "" {
		return nil, domain.Errorf(domain.KindFetchFailed, status, "the page had no readable content")
	}
	content, truncated := clip(answer.Content, req.MaxCharacters)
	return &domain.FetchResponse{URL: req.URL, Title: answer.Title, Content: content, Truncated: truncated}, nil
}
