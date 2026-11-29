// Package githubsignals is the narrow metadata/check adapter described in ADR 0004.
package githubsignals

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/outcome"
)

type Client struct {
	uiOrigin func() string
	appID    int64
	key      *rsa.PrivateKey
	http     *http.Client
	base     string
}

// New builds the GitHub evidence client. uiOrigin is a provider rather than a
// captured string because it comes from OAUTH_FRONTEND_URL, a hot-reloadable
// platform setting: each check render reads the current value, and the
// https-only sanitization runs per read (sanitizeUIOrigin) instead of once at
// construction. A nil provider disables run links.
func New(appID int64, pem string, uiOrigin func() string) (*Client, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(pem))
	if err != nil {
		return nil, fmt.Errorf("invalid GitHub App private key")
	}
	return &Client{uiOrigin: uiOrigin, appID: appID, key: key, base: "https://api.github.com", http: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// sanitizeUIOrigin keeps the previous constructor-time validation, applied at
// use: only a clean https origin may be embedded in a check summary link.
func sanitizeUIOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return strings.TrimRight(raw, "/")
}
func (c *Client) request(ctx context.Context, method, path, token string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	var rd io.Reader
	if in != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal, "GitHub request failed", nil, "ec1d3a9e-6a81-47a0-b0e5-d9a11876fc2a")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
	}
	if strings.Contains(res.Header.Get("Link"), `rel="next"`) {
		return fmt.Errorf("GitHub metadata pagination exceeds supported bound")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil {
		return err
	}
	if len(raw) > 2<<20 {
		return fmt.Errorf("GitHub response exceeds metadata bound")
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}
func (c *Client) token(ctx context.Context, id int64) (string, error) {
	now := time.Now()
	claims := jwt.MapClaims{"iss": fmt.Sprint(c.appID), "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(5 * time.Minute).Unix()}
	app, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(c.key)
	if err != nil {
		return "", err
	}
	var result struct {
		Token     string
		ExpiresAt time.Time `json:"expires_at"`
	}
	err = c.request(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", id), app, map[string]any{}, &result)
	if err != nil {
		return "", err
	}
	if result.Token == "" || !result.ExpiresAt.After(now) {
		return "", fmt.Errorf("GitHub returned no valid installation token")
	}
	return result.Token, nil
}
func repoPath(repo string) string {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return "/invalid"
	}
	return "/repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
}
func (c *Client) Snapshot(ctx context.Context, m outcome.GitHubMapping, j outcome.GitHubJob) (outcome.GitHubSnapshot, error) {
	var out outcome.GitHubSnapshot
	token, err := c.token(ctx, m.ID)
	if err != nil {
		return out, err
	}
	prefix := repoPath(j.Repository)
	var pr struct {
		State, Body string
		MergedAt    *time.Time `json:"merged_at"`
		MergeSHA    string     `json:"merge_commit_sha"`
		Head        struct{ SHA string }
	}
	if err = c.request(ctx, "GET", fmt.Sprintf("%s/pulls/%d", prefix, j.PRNumber), token, nil, &pr); err != nil {
		return out, err
	}
	if len(pr.Head.SHA) != 40 {
		return out, fmt.Errorf("missing PR head")
	}
	out.HeadSHA = pr.Head.SHA
	out.MergeSHA = pr.MergeSHA
	out.State = pr.State
	out.MergedAt = pr.MergedAt
	out.RunIDs = outcome.GitHubRunIDs(pr.Body)
	var commits []struct{ Commit struct{ Message string } }
	if err = c.request(ctx, "GET", fmt.Sprintf("%s/pulls/%d/commits?per_page=100", prefix, j.PRNumber), token, nil, &commits); err != nil {
		return out, err
	}
	for _, commit := range commits {
		out.RunIDs = append(out.RunIDs, outcome.GitHubRunIDs(commit.Commit.Message)...)
	}
	seen := map[string]bool{}
	ids := []string{}
	for _, id := range out.RunIDs {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	out.RunIDs = ids
	if len(ids) > 100 {
		return out, fmt.Errorf("PR has more than 100 run links")
	}
	var checks struct {
		Total int `json:"total_count"`
		Runs  []struct {
			ID                       int64
			Name, Status, Conclusion string
			HeadSHA                  string `json:"head_sha"`
		} `json:"check_runs"`
	}
	if err = c.request(ctx, "GET", prefix+"/commits/"+url.PathEscape(out.HeadSHA)+"/check-runs?per_page=100&filter=latest", token, nil, &checks); err != nil {
		return out, err
	}
	if checks.Total > 100 {
		return out, fmt.Errorf("head has too many checks")
	}
	type result struct {
		id    int64
		green bool
	}
	results := map[string]result{}
	for _, check := range checks.Runs {
		if check.HeadSHA == out.HeadSHA && check.ID > results[check.Name].id {
			results[check.Name] = result{check.ID, check.Status == "completed" && check.Conclusion == "success"}
		}
	}
	var statuses struct {
		Statuses []struct {
			ID             int64
			Context, State string
		}
	}
	if err = c.request(ctx, "GET", prefix+"/commits/"+url.PathEscape(out.HeadSHA)+"/status?per_page=100", token, nil, &statuses); err != nil {
		return out, err
	}
	for _, status := range statuses.Statuses {
		if _, exists := results[status.Context]; !exists {
			results[status.Context] = result{status.ID, status.State == "success"}
		}
	}
	out.CIGreen = len(m.RequiredChecks) > 0
	for _, required := range m.RequiredChecks {
		if !results[required].green {
			out.CIGreen = false
		}
	}
	var reviews []struct{ State string }
	if err = c.request(ctx, "GET", fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", prefix, j.PRNumber), token, nil, &reviews); err != nil {
		return out, err
	}
	out.ReviewRounds = len(reviews)
	for _, review := range reviews {
		if review.State == "CHANGES_REQUESTED" {
			out.ChangesRequested++
		}
	}
	return out, nil
}
func (c *Client) Check(ctx context.Context, m outcome.GitHubMapping, j outcome.GitHubJob, check outcome.GitHubCheck) (int64, error) {
	token, err := c.token(ctx, m.ID)
	if err != nil {
		return 0, err
	}
	prefix := repoPath(j.Repository)
	var existing struct {
		Total int `json:"total_count"`
		Runs  []struct {
			ID         int64
			ExternalID string `json:"external_id"`
			App        struct{ ID int64 }
		} `json:"check_runs"`
	}
	if err = c.request(ctx, "GET", prefix+"/commits/"+url.PathEscape(check.HeadSHA)+"/check-runs?check_name=Tokamak%20cost&per_page=100", token, nil, &existing); err != nil {
		return 0, err
	}
	if existing.Total > 100 {
		return 0, fmt.Errorf("too many cost checks to reconcile")
	}
	id := int64(0)
	for _, v := range existing.Runs {
		if v.ExternalID == check.ExternalID && v.App.ID == c.appID && v.ID > id {
			id = v.ID
		}
	}

	if c.uiOrigin != nil {
		if origin := sanitizeUIOrigin(c.uiOrigin()); origin != "" {
			for _, id := range check.RunIDs {
				check.Summary += fmt.Sprintf("[Run %s](%s/settings/runs/%s)\n", id, origin, id)
			}
		}
	}
	body := map[string]any{"name": "Tokamak cost", "head_sha": check.HeadSHA, "external_id": check.ExternalID, "status": "completed", "conclusion": "neutral", "output": map[string]string{"title": "Workload cost evidence", "summary": check.Summary}}
	path := prefix + "/check-runs"
	method := "POST"
	if id > 0 {
		path += fmt.Sprintf("/%d", id)
		method = "PATCH"
	}
	var res struct{ ID int64 }
	if err = c.request(ctx, method, path, token, body, &res); err != nil {
		return 0, err
	}
	if res.ID <= 0 {
		return 0, fmt.Errorf("GitHub returned no check ID")
	}
	return res.ID, nil
}
