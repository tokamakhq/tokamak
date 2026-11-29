package responses

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// websocketNotSupported is the code on the 426 body. Codex does not read the
// body (it falls back on the status alone); the code is for a person reading
// the response.
const websocketNotSupported = "websocket_not_supported"

// WebSocketUpgradeRequired answers GET /v1/responses.
//
// A Codex configured by hand with WebSocket transport on (the Tokamak launcher
// sets supports_websockets = false) opens the Responses API with a WebSocket
// upgrade on GET /v1/responses. Core has never served that route, so the
// upgrade got a 404, which Codex 0.156.1 treats as a retryable failure: 5
// counted retries, 7 upgrade attempts, about 6.4 s, before it falls back to
// HTTPS. On 426 Upgrade Required it falls back at once (codex-rs
// core/src/client.rs, WebsocketStreamOutcome::FallbackToHttp).
//
// So an upgrade request gets 426 with an OpenAI-shaped error body, and core
// still does NOT serve Responses over WebSocket; that stays a non-goal.
//
// Everything else on the route is unchanged: a GET that is not a WebSocket
// upgrade gets exactly the 404 the unregistered route answered before (gin's
// default "404 page not found", text/plain).
func WebSocketUpgradeRequired(c *gin.Context) {
	if !isWebSocketUpgrade(c.Request) {
		c.Data(http.StatusNotFound, "text/plain", []byte("404 page not found"))
		return
	}
	c.JSON(http.StatusUpgradeRequired, ErrorResponse{Error: ErrorBody{
		Message: "Tokamak does not serve the Responses API over WebSocket. Send POST /v1/responses " +
			"over HTTPS instead (in Codex, set supports_websockets = false for this provider).",
		Type: "invalid_request_error",
		Code: strPtr(websocketNotSupported),
	}})
}

// isWebSocketUpgrade reports whether r asks to switch to WebSocket: an Upgrade
// header naming the websocket token (RFC 6455 §4.1), case-insensitively.
func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, v := range r.Header.Values("Upgrade") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "websocket") {
				return true
			}
		}
	}
	return false
}

func strPtr(s string) *string { return &s }
