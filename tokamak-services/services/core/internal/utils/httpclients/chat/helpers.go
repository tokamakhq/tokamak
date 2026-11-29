package chat

import (
	"strings"

	"resty.dev/v3"
)

// normalizeBaseURL trims whitespace and a trailing slash from a provider base URL.
func normalizeBaseURL(baseURL string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/")
}

// statusCode is the response status, 0 when there was no response.
func statusCode(resp *resty.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode()
}
