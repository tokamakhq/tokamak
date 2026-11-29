// Package refusaldialect decides which error dialect an admission refusal is
// written in on the frozen inference routes (an AZ-30 revision).
//
// WHY. AZ-30 gives every admission refusal one flat envelope on every route:
// `{"error":"<code>","message":...,<siblings>}`. That is not the error shape
// the agent CLIs parse. Claude Code and omp read Anthropic's
// `{"type":"error","error":{"type","message"}}` on /v1/messages; Codex and the
// OpenAI SDKs read `{"error":{"message","type","code"}}` on /v1/chat/completions
// and /v1/responses. With the flat envelope they cannot find the message, so a
// 402 shows as a generic failure.
//
// WHAT CHANGES. With a route switched on, the refusal is written in that route's
// dialect: the `error` field becomes the dialect's error OBJECT (carrying the
// Tokamak code in `error.code`), and everything else the flat envelope carried
// beside it — `billing`, `result`, `retryable`, `retry_after_seconds` — stays a
// top-level sibling. The HTTP status, `Retry-After` and every other header are
// unchanged, so no client's retry behaviour changes; only what it can read does.
//
// WHY A PER-ROUTE SWITCH. Replacing the top-level `error` string with an object
// breaks any consumer that string-matches `error`, and these routes are the
// frozen public API. So the dialect bodies are opt-in per route
// (TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS), off by default, and the flat
// envelope is byte-identical while a route is off. See the frozen-API exception
// recorded next to R11 in tokamak-services/AGENTS.md.
//
// Only admission refusals go through here: the credit gate, the usage-limit
// 429 and traffic-guard. Provider errors are relayed as the provider sent them.
// A handler's own request errors are out of scope and keep whatever shape that
// handler writes: /v1/messages and /v1/responses already answer in their
// dialect, but /v1/chat/completions still writes some of its own errors (an
// unknown model's 404, for one) as the platform envelope
// `{"code":"<uuid>","error":"<text>","message":...}`, switch or no switch.
package refusaldialect

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// Dialect is the error shape a refusal is written in.
type Dialect uint8

const (
	// Flat is the AZ-30 envelope, `{"error":"<code>","message":...}`. It is the
	// default on the three frozen dialect routes, and the only shape on System
	// One. The Images API is not frozen and always answers in OpenAI's shape.
	Flat Dialect = iota
	// Anthropic is `{"type":"error","error":{"type","message","code"}}`.
	Anthropic
	// OpenAI is `{"error":{"message","type","param","code"}}`, which both Chat
	// Completions and Responses clients decode.
	OpenAI
)

// Route names accepted by TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS.
const (
	RouteChat      = "chat"
	RouteMessages  = "messages"
	RouteResponses = "responses"
	RouteAll       = "all"
)

// Routes records which frozen routes answer refusals in their own dialect.
type Routes struct {
	Chat      bool
	Messages  bool
	Responses bool
}

// Any reports whether any route is switched on.
func (r Routes) Any() bool { return r.Chat || r.Messages || r.Responses }

// RoutesFrom maps the configured route names onto Routes. Names are matched
// case-insensitively; config.Load has already refused unknown ones.
func RoutesFrom(names []string) Routes {
	var r Routes
	for _, name := range names {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case RouteAll:
			r = Routes{Chat: true, Messages: true, Responses: true}
		case RouteChat:
			r.Chat = true
		case RouteMessages:
			r.Messages = true
		case RouteResponses:
			r.Responses = true
		}
	}
	return r
}

// contextKey is where Middleware records the dialect for the matched route.
const contextKey = "tokamak.refusal_dialect"

// Middleware records, for the route gin matched, which dialect a refusal on it
// is written in. It must run ahead of every writer that consults Of —
// v1_route.go mounts it on the /v1 group before traffic-guard.
//
// The route is read from c.FullPath(), the registered pattern, never from the
// raw URL, so a path a caller spells differently cannot pick a dialect.
func Middleware(routes Routes) gin.HandlerFunc {
	return func(c *gin.Context) {
		if d := ForPath(routes, c.FullPath()); d != Flat {
			c.Set(contextKey, d)
		}
		c.Next()
	}
}

// ForPath is the dialect a registered route pattern answers refusals in.
func ForPath(routes Routes, fullPath string) Dialect {
	switch {
	case fullPath == "/v1/chat/completions":
		if routes.Chat {
			return OpenAI
		}
	case fullPath == "/v1/messages" || strings.HasPrefix(fullPath, "/v1/messages/"):
		if routes.Messages {
			return Anthropic
		}
	case fullPath == "/v1/responses" || strings.HasPrefix(fullPath, "/v1/responses/"):
		if routes.Responses {
			return OpenAI
		}
	case strings.HasPrefix(fullPath, "/v1/images/"):
		// Not a frozen route and not behind the switch: the Images API is
		// OpenAI's and its clients (the OpenAI SDKs) read `error.message`.
		return OpenAI
	}
	return Flat
}

// Of is the dialect the current request's refusals are written in; Flat when
// the middleware did not run or the route is switched off.
func Of(c *gin.Context) Dialect {
	if c == nil {
		return Flat
	}
	if v, ok := c.Get(contextKey); ok {
		if d, ok := v.(Dialect); ok {
			return d
		}
	}
	return Flat
}

// Envelope builds the refusal body in dialect d. code is the Tokamak refusal
// code, message the sentence the caller is shown, and siblings the fields the
// flat envelope carries beside `error` and `message`; they stay top-level.
//
// For Flat it returns the AZ-30 envelope exactly as the writers built it before
// the dialects existed: `error` is the code and `message` sits beside it.
func Envelope(d Dialect, status int, code, message string, siblings gin.H) gin.H {
	body := gin.H{}
	for k, v := range siblings {
		body[k] = v
	}
	switch d {
	case Anthropic:
		body["type"] = "error"
		body["error"] = gin.H{
			"type":    AnthropicErrorType(status),
			"message": message,
			"code":    code,
		}
	case OpenAI:
		body["error"] = gin.H{
			"message": message,
			"type":    OpenAIErrorType(status),
			"param":   nil,
			"code":    code,
		}
	default:
		body["error"] = code
		body["message"] = message
	}
	return body
}

// AnthropicErrorType is the Anthropic `error.type` for a status, from
// Anthropic's published error list. Claude Code and the Anthropic SDKs branch
// on the status; the type is what they print.
func AnthropicErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusPaymentRequired:
		return "billing_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == 529:
		return "overloaded_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

// OpenAIErrorType is the OpenAI-style `error.type` for a status. It matches the
// types the Responses handler already writes for its own errors, plus
// billing_error for 402, which OpenAI does not define.
//
// None of these is a type Codex gives special meaning to (it reads
// `usage_limit_reached`, `usage_not_included` and `insufficient_quota` on a
// 429), so a refusal written this way is classified exactly as the flat one
// was: by status.
func OpenAIErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusPaymentRequired:
		return "billing_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}
