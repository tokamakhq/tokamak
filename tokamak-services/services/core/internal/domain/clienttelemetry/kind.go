package clienttelemetry

// Kind is the canonical meaning of a telemetry record, independent of which
// client sent it and what that client called it. The adapter registry maps
// every client's own vocabulary onto this one; the session fold, the
// timeline and the insight queries read Kind and never a client's names.
//
// Adding a client is adding a table (adapter_<client>.go), not a new column
// or a new query.
type Kind string

const (
	// Log/event kinds — one record per occurrence, counted by the fold.
	KindUserPrompt        Kind = "user_prompt"        // the person asked something
	KindAPIRequest        Kind = "api_request"        // one inference call the client made
	KindAPIError          Kind = "api_error"          // an inference call failed (client's view)
	KindToolResult        Kind = "tool_result"        // a tool ran and returned
	KindToolDecision      Kind = "tool_decision"      // the person accepted / rejected a tool use
	KindAssistantResponse Kind = "assistant_response" // the model answered
	KindSessionStart      Kind = "session_start"      // the client started a session / conversation
	KindSessionEnd        Kind = "session_end"
	KindTurn              Kind = "turn"         // one agent loop iteration (not counted as a prompt)
	KindStreamEvent       Kind = "stream_event" // one SSE / websocket frame the client logged
	KindRetriesExhausted  Kind = "api_retries_exhausted"
	KindRefusal           Kind = "api_refusal"
	KindCompaction        Kind = "compaction"
	KindSubagent          Kind = "subagent_completed"
	KindSkill             Kind = "skill_activated"
	KindSpan              Kind = "span" // a trace span the operation attribute did not classify

	// Metric kinds — numeric points; only delta-temporality values fold.
	KindTokenUsage Kind = "token_usage" // Attrs["type"]: input | output | cache_read | cache_creation | reasoning | total
	// KindTokenTotals: a token metric that carries no session identity while
	// another record of the same client reports the same counts per session
	// (Codex's codex.turn.token_usage vs its response.completed event).
	// Stored for inspection, never folded, so nothing is counted twice.
	KindTokenTotals Kind = "token_totals"
	KindCost        Kind = "cost"          // the client's own USD estimate
	KindLinesOfCode Kind = "lines_of_code" // Attrs["type"]: added | removed
	KindCommit      Kind = "commit"
	KindPullRequest Kind = "pull_request"
	KindActiveTime  Kind = "active_time" // seconds the person was active
	KindLatency     Kind = "latency"     // a duration distribution; not folded

	// KindUnknown: the name sits in a known client namespace but no table maps
	// it (kept, so the vocabulary sampler and a later mapping can use it).
	KindUnknown Kind = "unknown"
)

// Canonical Attrs["type"] values. Client spellings (cacheRead, cached_input,
// gen_ai.token.type=input …) are folded onto these by the adapters.
const (
	TypeInput         = "input"
	TypeOutput        = "output"
	TypeCacheRead     = "cache_read"
	TypeCacheCreation = "cache_creation"
	TypeReasoning     = "reasoning"
	TypeTotal         = "total"
	TypeAdded         = "added"
	TypeRemoved       = "removed"
)

// PromptID / RequestRef / LaunchID bounds (the schema CHECK).
const (
	MaxLaunchIDLength   = 64
	MaxPromptIDLength   = 128
	MaxRequestRefLength = 128
)
