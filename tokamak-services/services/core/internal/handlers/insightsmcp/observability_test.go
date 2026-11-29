package insightsmcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
	grantaccess "tokamak/contract/insightsaccess"
)

func TestProtocolMonitoringIncludesSDKRejectionsAndToolErrors(t *testing.T) {
	previous := log.Logger
	var output bytes.Buffer
	log.Logger = zerolog.New(zerolog.SyncWriter(&output))
	t.Cleanup(func() { log.Logger = previous })
	actor := testActor(grantaccess.UsagePermission, grantaccess.InsightsPermission)
	server, _ := testHTTPServer(t, actor)
	for _, test := range []struct{ body, want string }{
		{`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"never-log-client","version":"1"}}}`, "success"},
		{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "success"},
		{`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`, "success"},
		{`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "success"},
		{`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "success"},
		{`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tokamak_usage_summary","arguments":{"user_email":"` + actor.Email + `"}}}`, "success"},
		{`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"tokamak_usage_summary","arguments":{"user_email":"` + actor.Email + `","organization_id":999}}}`, "denied"},
		{`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"tokamak_usage_summary","arguments":{"never-log-argument":"never-log-secret"}}}`, "invalid"},
		{`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"never-log-tool"}}`, "invalid"},
		{`{"jsonrpc":"2.0","id":7,"method":"never-log-method"}`, "invalid"},
		{`{"broken":"never-log-malformed"`, "invalid"},
	} {
		output.Reset()
		request, err := http.NewRequest("POST", server.URL+"/v1/mcp", strings.NewReader(test.body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", "2025-11-25")
		request.Header.Set(grantaccess.EmailHeader, actor.Email)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		count := 0
		httpCount := 0
		for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
			var event map[string]any
			if json.Unmarshal([]byte(line), &event) != nil {
				continue
			}
			if event["message"] == "mcp_http_access" {
				httpCount++
				require.NotEqual(t, "cancelled", event["outcome"], "normal cleanup must not turn a completed request into a cancellation")
			}
			if event["message"] != "mcp_protocol_access" {
				continue
			}
			count++
			require.Equal(t, test.want, event["outcome"], "%s", test.body)
			require.EqualValues(t, 42, event["organization_id"])
		}
		require.Equal(t, 1, count, "%s", test.body)
		require.Equal(t, 1, httpCount, "%s", test.body)
		require.NotContains(t, output.String(), "never-log")
	}
}
