// Package sessionroute derives the routing-only session key for one request
// and feeds the repeat-prompt counter.
//
// The raw session id is read ONCE per request, in this order:
//
//  1. the body session: the session_id in Claude Code's metadata.user_id (or
//     a declared metadata session), else prompt_cache_key (Codex, omp);
//  2. the session headers: the usagemeta spellings, Codex's session-id among
//     them, then X-Claude-Code-Session-Id;
//  3. X-Tokamak-Launch-Id, as a routing fallback only. The forward strips it
//     upstream (infra/inference tokamakClientHeaders); it is read here, from
//     the inbound request, before that happens.
//
// Only routing reads the result: endpoint hashing, Claude Pool affinity and
// tokamak_inference_repeat_prompt_total, and each sees only a key hashed with
// the server secret (domain/sessionrouting). Usage attribution does not move
// to it: the usage row's client_session_id is still usagemeta's, and a launch
// id never becomes one.
package sessionroute

import (
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/clientidentity"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/sessionrouting"
	"tokamak/core/internal/handlers/usagemeta"
	middlewares "tokamak/core/internal/middleware"
)

const rawKey = "tokamak.sessionroute.raw"

// PromptIDHeader is Claude Code's per-turn hint header, shared by the main
// turn and its subagent calls. When present it is the repeat counter's
// prompt id.
const PromptIDHeader = "X-Claude-Code-Prompt-Id"

// maxPromptIDLength bounds the header value hashed into the repeat key.
const maxPromptIDLength = 128

// Raw is the request's raw routing session id, "" when it carries none. It is
// derived once and memoized on the context. Never log it, never label a
// metric with it: hash it first (EndpointKey, AffinityKey).
func Raw(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if v, ok := c.Get(rawKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	s := derive(c)
	c.Set(rawKey, s)
	return s
}

func derive(c *gin.Context) string {
	if raw, ok := middlewares.RawBody(c); ok {
		if s := usagemeta.BodySession(c, raw); s != "" {
			return s
		}
	}
	if s := usagemeta.HeaderSession(c); s != "" {
		return s
	}
	if s, ok := usagemeta.Label(c.GetHeader(usagemeta.LaunchHeader), usagemeta.MaxLaunchIDLength); ok {
		return s
	}
	return ""
}

// OrgID is the organization the keys are scoped to: the authenticated
// principal's, never a header. 0 when the request carries none.
func OrgID(c *gin.Context) int64 {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		return ar.Principal.OrgID
	}
	return 0
}

// EndpointKey is HMAC(secret, org ‖ session) for this request, the key the
// forward's endpoint choice hashes. Zero when the request has no session.
func EndpointKey(c *gin.Context) sessionrouting.Key {
	return sessionrouting.Default().Endpoint(OrgID(c), Raw(c))
}

// AffinityKey is HMAC(secret, org ‖ user ‖ model ‖ session) for this
// request, the Claude Pool's credential-affinity key.
func AffinityKey(c *gin.Context, orgID int64, userID uint, model string) sessionrouting.Key {
	return sessionrouting.Default().Affinity(orgID, userID, model, Raw(c))
}

// ── the repeat-prompt counter ───────────────────────────────────────────────

var repeats = sessionrouting.NewRepeatDetector(sessionrouting.RepeatCapacity, sessionrouting.RepeatWindow)

// repeatPaths are the dialects whose bodies carry a conversation.
var repeatPaths = map[string]bool{
	"/v1/chat/completions": true,
	"/v1/messages":         true,
	"/v1/responses":        true,
}

// RepeatMiddleware counts tokamak_inference_repeat_prompt_total: a
// generation whose session key and prompt id were seen on this replica
// within sessionrouting.RepeatWindow. It runs before traffic-guard, so a
// client resending a turn that traffic-guard refused is counted too. It
// never changes the request. A request with no session, or no prompt id
// (no hint header and no user message), is not counted.
func RepeatMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == "POST" && repeatPaths[c.FullPath()] {
			ObserveRepeat(c, repeats)
		}
		c.Next()
	}
}

// ObserveRepeat checks one request against d and counts a repeat. Exported
// for tests, which pass their own detector.
func ObserveRepeat(c *gin.Context, d *sessionrouting.RepeatDetector) bool {
	session := EndpointKey(c)
	if session.IsZero() {
		return false
	}
	var promptID []byte
	if h := strings.TrimSpace(c.GetHeader(PromptIDHeader)); h != "" && len(h) <= maxPromptIDLength {
		promptID = append([]byte("h:"), h...)
	} else if raw, ok := middlewares.RawBody(c); ok {
		digest, ok := sessionrouting.PromptDigest(raw)
		if !ok {
			return false
		}
		promptID = append([]byte("b:"), digest...)
	} else {
		return false
	}
	if !d.Seen(sessionrouting.RepeatKey(session, promptID)) {
		return false
	}
	inferencemetrics.ObserveRepeatPrompt(ClientLabel(c))
	return true
}

// ClientLabel folds the request's client onto the counter's allow-list:
// claude, codex, omp, other. The declared X-Client-Name first, then the
// User-Agent's product token, as usage metadata does.
func ClientLabel(c *gin.Context) string {
	name := "unknown"
	if cn := c.GetHeader("X-Client-Name"); cn != "" {
		name = clientidentity.Normalize(cn)
	}
	if name == "unknown" {
		name = clientidentity.FromUserAgent(c.GetHeader("User-Agent"))
	}
	switch name {
	case "claude-code", "claude-cowork":
		return inferencemetrics.RepeatClientClaude
	case "codex-cli", "codex-app":
		return inferencemetrics.RepeatClientCodex
	case "oh-my-pi":
		return inferencemetrics.RepeatClientOmp
	default:
		return inferencemetrics.Other
	}
}
