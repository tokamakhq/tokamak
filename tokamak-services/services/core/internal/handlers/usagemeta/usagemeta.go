// Package usagemeta collects the request-scoped analytics dimensions every
// usage event shares — caller identification headers, the request id, and
// the authenticated API key — so the four inference write paths (chat,
// messages, responses, passthrough) stamp identical metadata instead of
// re-implementing the extraction. Web-layer glue by design: it reads gin
// state so the domain packages don't have to (R1).
package usagemeta

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"tokamak/core/internal/domain/routingcost"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/usagetracking"
	middlewares "tokamak/core/internal/middleware"
)

// Meta is the per-request analytics envelope.
type Meta struct {
	RunID *string

	RoutingDecision *string

	// WorkloadClass is X-Tokamak-Workload-Class after NormalizeWorkloadClass;
	// nil when the header was absent or did not pass the shape check.
	WorkloadClass *string
	UserAgent     *string
	ClientName    *string
	RequestID     *string
	APIKeyID      *string
	// AgentType / AgentID / AgentRevision are the authenticated key's manual
	// agent classification as admitted for THIS request (delegation claims
	// tokamak.principal.agent_*). Nil when the key is unassigned or the
	// caller did not authenticate with a key. Stamped on every write path so
	// an owner's later reassignment changes future rows only.
	AgentType     *string
	AgentID       *string
	AgentRevision *int
	// LaunchID is X-Tokamak-Launch-Id: the id `tokamak launch` minted for the
	// agent process and also put on its OTLP exports. ClientSessionID is the
	// session id the agent attached to the request itself (Forward sets it
	// from the body; headers and the raw body are the fallbacks). When the
	// request carried neither, ClientSessionID is the ConversationSessionPrefix
	// id derived from the conversation the body continues (ConversationFor).
	// Both are what Insights joins client telemetry to this row by,
	// and both are labels: bounded, shape-checked, never authorization.
	LaunchID        *string
	ClientSessionID *string
	// Tags are the caller's X-Tokamak-Tag labels after NormalizeTags: sorted,
	// de-duplicated, at most MaxTags. TagsRejected counts the values dropped for
	// shape or count so a capture record can say a tag never landed. Labels only
	// — never authorization, routing or pricing (docs/reference/tags.md).
	Tags         []string
	TagsRejected int
}

// Collect extracts the envelope from the request context. Empty values stay
// nil so the columns read NULL rather than "".
func Collect(c *gin.Context) Meta {
	m := Meta{RoutingDecision: routingcost.JSON(c.Request.Context()), APIKeyID: middlewares.APIKeyIDFromContext(c)}
	if id, ok := c.Get("validated_workload_run_id"); ok {
		if v, ok := id.(string); ok {
			m.RunID = &v
		}
	}
	// The token_usage shape CHECK wants the identity, its type and a positive
	// revision together or all absent, and the batch writer sends a whole
	// batch in one statement — so the triple is stamped together or not at
	// all here, without relying on the ingress that always supplies all three.
	// agent_revision is a 32-bit column while the claim is int64 (it counts owner
	// edits of one key, so the range is unreachable); a value beyond it drops the
	// whole triple rather than wrapping.
	if agent := middlewares.AgentAttributionFromContext(c); agent != nil && agent.ID != "" && agent.Type != "" && agent.Revision > 0 && agent.Revision <= math.MaxInt32 {
		id, typ, rev := agent.ID, agent.Type, int(agent.Revision)
		m.AgentID = &id
		m.AgentType = &typ
		m.AgentRevision = &rev
	}
	ua := c.GetHeader("User-Agent")
	if ua != "" {
		m.UserAgent = &ua
	}
	// The declared label first; the User-Agent's product token when the
	// caller sent none or one this deployment does not know. Several clients
	// reach us without the header — OpenCode and Pi keep it in a provider
	// file they do not forward, and DeepSeek Harness configured by hand
	// rather than through `tokamak launch` never has it — so their traffic
	// arrived as "unknown" while the User-Agent named them. A label is never invented:
	// an unrecognised agent stays unknown. Codex CLI and the Codex app share
	// one config file, so one launcher's header can ride on the other
	// client's requests; clientNameOf reconciles that.
	m.ClientName = clientNameOf(c)
	if wc, ok := NormalizeWorkloadClass(c.GetHeader(WorkloadClassHeader)); ok {
		m.WorkloadClass = &wc
	}
	if rid := middlewares.RequestIDFromContext(c); rid != "" {
		m.RequestID = &rid
	}
	if id, ok := Label(c.GetHeader(LaunchHeader), MaxLaunchIDLength); ok {
		m.LaunchID = &id
	}
	if id := clientSessionOf(c); id != "" {
		m.ClientSessionID = &id
	} else if _, derived := ConversationFor(c); derived != "" {
		// No session id and no launch id: the conversation the body continues
		// stands in for the session the client did not name.
		m.ClientSessionID = &derived
	}
	m.Tags, m.TagsRejected = TagsFromHeaders(c.Request.Header)
	return m
}

// Apply stamps the envelope onto a usage event. RequestID only fills a nil
// field: the responses path deliberately keys its rows by the response
// public id and must keep doing so.
func (m Meta) Apply(e *usagetracking.UsageEvent) {
	if e == nil {
		return
	}
	e.RunID = m.RunID
	e.RoutingDecision = m.RoutingDecision
	e.UserAgent = m.UserAgent
	e.ClientName = m.ClientName
	e.WorkloadClass = m.WorkloadClass
	e.APIKeyID = m.APIKeyID
	e.AgentType = m.AgentType
	e.AgentID = m.AgentID
	e.AgentRevision = m.AgentRevision
	e.LaunchID = m.LaunchID
	e.ClientSessionID = m.ClientSessionID
	e.Tags = m.Tags
	if e.RequestID == nil {
		e.RequestID = m.RequestID
	}
}

// Millis returns the elapsed wall time since start as a *int millisecond
// count, clamped to zero. Nil when start is the zero time.
func Millis(start time.Time) *int {
	if start.IsZero() {
		return nil
	}
	return MillisBetween(start, time.Now())
}

// MillisBetween returns end−start in milliseconds as *int, nil when either
// bound is the zero time, clamped to zero for non-monotonic inputs.
func MillisBetween(start, end time.Time) *int {
	if start.IsZero() || end.IsZero() {
		return nil
	}
	ms := int(end.Sub(start).Milliseconds())
	if ms < 0 {
		ms = 0
	}
	return &ms
}

// WorkloadClassHeader is the request header a caller uses to say what kind of
// work a request was, so analytics can compare cost per outcome across classes
// of work and not only across models. The Tokenomics Foundation's Big-T
// framework will name the classes; until it does the vocabulary is open (see
// docs/reference/workload-class.md for the starter set).
const WorkloadClassHeader = "X-Tokamak-Workload-Class"

// maxWorkloadClassLen matches the column's CHECK in the schema.
const maxWorkloadClassLen = 64

var workloadClassShape = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,63}$`)

// NormalizeWorkloadClass trims, lower-cases and shape-checks a header value.
// ok is false for an absent, empty, over-long or malformed value, and the
// caller writes NULL: a class that would have failed the column constraint is
// dropped here rather than failing the whole usage batch on the hot path.
func NormalizeWorkloadClass(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || len(v) > maxWorkloadClassLen || !workloadClassShape.MatchString(v) {
		return "", false
	}
	return v, true
}

// ── Tags ────────────────────────────────────────────────────────────

// TagHeader is the request header a caller labels a request with, repeatable
// and comma-separated: `X-Tokamak-Tag: exp-42, task:pick-and-place`.
// TagHeaderAlias is the unprefixed spelling, accepted for one release.
const (
	TagHeader      = "X-Tokamak-Tag"
	TagHeaderAlias = "Tokamak-Tag"
	// MaxTags bounds the labels one request carries; the rest are dropped.
	MaxTags = 16
	// maxTagLen matches the {0,63} bound in tagShape; the database does not
	// enforce it.
	maxTagLen = 64
)

var tagShape = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/@-]{0,63}$`)

// NormalizeTag trims, lower-cases and shape-checks one tag value.
func NormalizeTag(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || len(v) > maxTagLen || !tagShape.MatchString(v) {
		return "", false
	}
	return v, true
}

// NormalizeTags splits every value on commas, normalises each part, removes
// duplicates and sorts. rejected counts non-empty parts that failed the shape
// check plus those beyond MaxTags. A malformed tag is dropped, never an error:
// a label must not fail an inference call.
func NormalizeTags(values []string) (tags []string, rejected int) {
	seen := map[string]bool{}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.TrimSpace(part) == "" {
				continue
			}
			tag, ok := NormalizeTag(part)
			if !ok {
				rejected++
				continue
			}
			if !seen[tag] {
				seen[tag] = true
				tags = append(tags, tag)
			}
		}
	}
	sort.Strings(tags)
	if len(tags) > MaxTags {
		rejected += len(tags) - MaxTags
		tags = tags[:MaxTags]
	}
	return tags, rejected
}

// MergeTags unions tag sets under the same MaxTags bound, giving earlier sets
// priority: tags are taken set by set, in order and de-duplicated, until the
// bound is reached, and only then sorted. The caller passes the request's own
// tags first and organization defaults after, so a default can fill a free
// slot but never push out a request tag, however it sorts. Values are
// normalised as NormalizeTags does; malformed ones are dropped.
func MergeTags(sets ...[]string) []string {
	var tags []string
	seen := map[string]bool{}
	for _, set := range sets {
		for _, value := range set {
			for _, part := range strings.Split(value, ",") {
				if len(tags) == MaxTags {
					sort.Strings(tags)
					return tags
				}
				tag, ok := NormalizeTag(part)
				if !ok || seen[tag] {
					continue
				}
				seen[tag] = true
				tags = append(tags, tag)
			}
		}
	}
	sort.Strings(tags)
	return tags
}

// TagsFromHeaders reads every X-Tokamak-Tag and Tokamak-Tag occurrence.
func TagsFromHeaders(h http.Header) ([]string, int) {
	if h == nil {
		return nil, 0
	}
	values := append(append([]string{}, h.Values(TagHeader)...), h.Values(TagHeaderAlias)...)
	if len(values) == 0 {
		return nil, 0
	}
	return NormalizeTags(values)
}

// ── Insights link identities ──────────────────────────────────────────

// LaunchHeader carries the launch id `tokamak launch` mints once per agent
// process and sends on every inference request AND every OTLP export.
const LaunchHeader = "X-Tokamak-Launch-Id"

// ClientSessionKey is the gin context key a handler that has already parsed
// the request body sets (passthrough.Forward does) so Collect need not read
// the body a second time. The value is the session id found, or "" when the
// body was read and carried none — both mean "already parsed", so the raw
// body fallback below is skipped either way.
const ClientSessionKey = "tokamak.client_session_id"

// MaxLaunchIDLength and MaxClientSessionIDLength bound the two labels; the
// session bound matches clienttelemetry.MaxSessionIDLength so the same id
// from both sides folds into one client_sessions row.
const (
	MaxLaunchIDLength        = 64
	MaxClientSessionIDLength = 64
	maxUpstreamRequestIDLen  = 128
)

// labelShape is the same alphabet the telemetry parser admits for a session
// id: an identifier, never free text.
var labelShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+\[\]-]*$`)

// Label trims a client-supplied identifier and admits it only when it is
// non-empty, within limit and identifier-shaped. Anything else is dropped,
// never truncated: a truncated id would join to nothing on the other side.
func Label(raw string, limit int) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > limit || !labelShape.MatchString(v) {
		return "", false
	}
	return v, true
}

// UpstreamRequestID is the request id the CLIENT saw on the response: the
// upstream's own `request-id` / `x-request-id` when it sent one, else the
// gateway request id the forward added in its place. Claude Code records it
// as api_request.request_id; the reconciler joins on it first.
func UpstreamRequestID(upstream map[string][]string, gatewayRequestID string) *string {
	for _, name := range []string{"Request-Id", "X-Request-Id"} {
		for _, v := range upstream[name] {
			if id, ok := Label(v, maxUpstreamRequestIDLen); ok {
				return &id
			}
		}
	}
	if id, ok := Label(gatewayRequestID, maxUpstreamRequestIDLen); ok {
		return &id
	}
	return nil
}

// clientSessionHeaders are the header spellings agents use for their own
// session identity (Codex sends session_id / conversation_id on Responses
// calls; OpenAI-style SDKs use the dashed forms). Both underscore and dash
// spellings are listed because net/http canonicalises them differently.
var clientSessionHeaders = []string{
	"X-Tokamak-Session-Id", "X-Session-Id", "Session-Id", "Session_id",
	"X-Conversation-Id", "Conversation-Id", "Conversation_id",
	"X-Thread-Id", "Thread-Id", "Thread_id",
}

// ClaudeCodeSessionHeader is Claude Code's own session header, stable across
// `--continue`. It is the LAST source clientSessionOf consults: after the body, after every header above, and after the raw-body
// fallback. Claude Code's session normally comes from the body
// (metadata.user_id), so the header only fills in for a body that carries
// none, and no request that any earlier source attributed changes. The id goes
// through Label like the others: over MaxClientSessionIDLength or of the wrong
// shape, it is dropped, never truncated.
const ClaudeCodeSessionHeader = "X-Claude-Code-Session-Id"

// ClientSession is the session id the client attached to the request — the
// same label Collect stamps on the usage row — or "" when it sent none. The
// model router keys its per-session memory on it.
func ClientSession(c *gin.Context) string { return clientSessionOf(c) }

func clientSessionOf(c *gin.Context) string {
	// bodyParsed distinguishes "a handler already walked the body" (key set,
	// possibly to "") from "nobody has looked yet" (key absent): only the
	// latter falls through to reading the raw body here.
	bodyParsed := false
	if v, ok := c.Get(ClientSessionKey); ok {
		if s, ok := v.(string); ok {
			bodyParsed = true
			if id, ok := Label(s, MaxClientSessionIDLength); ok {
				return id
			}
		}
	}
	for _, name := range clientSessionHeaders {
		if id, ok := Label(c.GetHeader(name), MaxClientSessionIDLength); ok {
			return id
		}
	}
	if !bodyParsed {
		if raw, ok := middlewares.RawBody(c); ok {
			if id := ClientSessionFromBody(raw); id != "" {
				return id
			}
		}
	}
	if id, ok := Label(c.GetHeader(ClaudeCodeSessionHeader), MaxClientSessionIDLength); ok {
		return id
	}
	return ""
}

// bodySessionMemoKey memoizes BodySession. It is deliberately NOT
// ClientSessionKey: setting that key changes clientSessionOf's source order
// (body before headers), and only passthrough.Forward may decide that, as it
// always has. A request the routing session key read early keeps the
// usage attribution it had.
const bodySessionMemoKey = "tokamak.client_session_id.body_memo"

// shapeSessionKey holds the body session a caller read in its own walk of
// the captured body (passthrough's single parse).
const shapeSessionKey = "tokamak.client_session_id.from_shape"

// RememberBodySession records ClientSessionFromBody's answer for the
// request's captured body, read by a caller that walked that body anyway, so
// BodySession does not decode it again. s must be exactly what
// ClientSessionFromBody(raw) returns.
func RememberBodySession(c *gin.Context, s string) {
	if c != nil {
		c.Set(shapeSessionKey, s)
	}
}

// RememberedBodySession is what RememberBodySession recorded, if anything.
func RememberedBodySession(c *gin.Context) (string, bool) {
	if c == nil {
		return "", false
	}
	v, ok := c.Get(shapeSessionKey)
	s, isString := v.(string)
	return s, ok && isString
}

// BodySession is ClientSessionFromBody for this request's raw body, read at
// most once per request: the first caller parses it, later callers (the
// routing session key, then passthrough.Forward) read the answer back. raw
// must be the request's captured raw body.
func BodySession(c *gin.Context, raw []byte) string {
	if c != nil {
		for _, key := range []string{shapeSessionKey, bodySessionMemoKey, ClientSessionKey} {
			if v, ok := c.Get(key); ok {
				if s, ok := v.(string); ok {
					return s
				}
			}
		}
	}
	s := ClientSessionFromBody(raw)
	if c != nil {
		c.Set(bodySessionMemoKey, s)
	}
	return s
}

// HeaderSession is the first session id the request's headers carry: the
// clientSessionHeaders spellings, then Claude Code's X-Claude-Code-Session-Id.
// It is the header half of clientSessionOf, for the routing-only session key
// (handlers/sessionroute), which reads the same sources in the same order
// minus the raw-body fallback it does itself.
func HeaderSession(c *gin.Context) string {
	for _, name := range clientSessionHeaders {
		if id, ok := Label(c.GetHeader(name), MaxClientSessionIDLength); ok {
			return id
		}
	}
	if id, ok := Label(c.GetHeader(ClaudeCodeSessionHeader), MaxClientSessionIDLength); ok {
		return id
	}
	return ""
}

// claudeUserIDSession reads the session id out of Claude Code's opaque
// metadata.user_id, which is either a JSON object with a session_id field
// or the older "user_<hash>_account_<uuid>_session_<uuid>" string.
var claudeUserIDSession = regexp.MustCompile(`(?:^|_)session_([A-Za-z0-9][A-Za-z0-9._:@+-]{7,63})$`)

// ClientSessionFromBody reads the session identity an agent attached to its
// request body, without decoding the body into anything:
//
//   - Anthropic Messages: metadata.user_id — Claude Code encodes its session
//     id in it (see claudeUserIDSession);
//   - OpenAI Responses / Chat: prompt_cache_key (Codex sets it to its
//     conversation id), then metadata.session_id / conversation_id /
//     thread_id when a caller declares one.
//
// The body is forwarded unchanged (passthrough) or decoded by the handler
// (transforming paths); this is a read for a label, never a mutation, and a
// body that is not a JSON object yields "".
func ClientSessionFromBody(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	open, err := dec.Token()
	if err != nil {
		return ""
	}
	if d, ok := open.(json.Delim); !ok || d != '{' {
		return ""
	}
	var fromMetadata, cacheKey string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			break
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			break
		}
		switch {
		case strings.EqualFold(key, "prompt_cache_key"):
			var s string
			if json.Unmarshal(value, &s) == nil {
				if id, ok := Label(s, MaxClientSessionIDLength); ok {
					cacheKey = id
				}
			}
		case strings.EqualFold(key, "metadata"):
			fromMetadata = sessionFromMetadata(value)
		}
		if fromMetadata != "" && cacheKey != "" {
			break
		}
	}
	if fromMetadata != "" {
		return fromMetadata
	}
	return cacheKey
}

// SessionFromMetadata is the session ClientSessionFromBody reads from a
// body's `metadata` value. Exported for passthrough's single-walk parse,
// which must read it exactly as ClientSessionFromBody does.
func SessionFromMetadata(raw json.RawMessage) string { return sessionFromMetadata(raw) }

func sessionFromMetadata(raw json.RawMessage) string {
	var meta map[string]json.RawMessage
	if json.Unmarshal(raw, &meta) != nil {
		return ""
	}
	for _, key := range []string{"session_id", "conversation_id", "thread_id"} {
		var s string
		if v, ok := meta[key]; ok && json.Unmarshal(v, &s) == nil {
			if id, ok := Label(s, MaxClientSessionIDLength); ok {
				return id
			}
		}
	}
	var userID string
	if v, ok := meta["user_id"]; ok && json.Unmarshal(v, &userID) == nil && userID != "" {
		var inner struct {
			SessionID string `json:"session_id"`
		}
		if strings.HasPrefix(strings.TrimSpace(userID), "{") && json.Unmarshal([]byte(userID), &inner) == nil {
			if id, ok := Label(inner.SessionID, MaxClientSessionIDLength); ok {
				return id
			}
		}
		if m := claudeUserIDSession.FindStringSubmatch(userID); m != nil {
			if id, ok := Label(m[1], MaxClientSessionIDLength); ok {
				return id
			}
		}
	}
	return ""
}
