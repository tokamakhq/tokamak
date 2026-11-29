package clienttelemetry

// The vocabulary tables, one per launched client. What each client actually
// sends is recorded in docs/reference/insights-data-model.md; the
// telemetry_vocabulary_samples table shows what arrived that no
// table maps yet.

// claudeShortEvents are the event names Claude Code writes into the
// event.name attribute WITHOUT its namespace (the namespaced form is the log
// body); Cowork emits the same names under its own service.name.
var claudeShortEvents = map[string]rule{
	"user_prompt":           {Kind: KindUserPrompt},
	"api_request":           {Kind: KindAPIRequest},
	"api_error":             {Kind: KindAPIError},
	"tool_result":           {Kind: KindToolResult},
	"tool_decision":         {Kind: KindToolDecision},
	"assistant_response":    {Kind: KindAssistantResponse},
	"api_retries_exhausted": {Kind: KindRetriesExhausted},
	"api_refusal":           {Kind: KindRefusal},
	"compaction":            {Kind: KindCompaction},
	"subagent_completed":    {Kind: KindSubagent},
	"skill_activated":       {Kind: KindSkill},
}

// claudeMetrics are Claude Code's counters. The client exports them with
// delta temporality and a `type` attribute for the token and line classes.
var claudeMetrics = map[string]rule{
	"claude_code.session.count":           {Kind: KindSessionStart},
	"claude_code.lines_of_code.count":     {Kind: KindLinesOfCode, TypeAttr: "type"},
	"claude_code.pull_request.count":      {Kind: KindPullRequest},
	"claude_code.commit.count":            {Kind: KindCommit},
	"claude_code.cost.usage":              {Kind: KindCost},
	"claude_code.token.usage":             {Kind: KindTokenUsage, TypeAttr: "type"},
	"claude_code.code_edit_tool.decision": {Kind: KindToolDecision},
	"claude_code.active_time.total":       {Kind: KindActiveTime},
}

var claudeTokenTypes = map[string]string{
	"input": TypeInput, "output": TypeOutput, "cacheRead": TypeCacheRead, "cacheCreation": TypeCacheCreation,
	"added": TypeAdded, "removed": TypeRemoved,
}

// codexEvents is the Codex CLI / Codex App vocabulary (codex-rs otel, names
// checked against rust-v0.155.0-alpha.9.2 and rust-v0.160.0
// otel/src/events/session_telemetry.rs and otel/src/metrics/names.rs). Every
// log record carries conversation.id; most metrics do not.
//
//   - Per-conversation tokens come from the response.completed stream event,
//     whose input count includes cache reads. The codex.turn.token_usage
//     histogram has no conversation.id, so folding it would book a turn's
//     tokens to a launch-wide pseudo-session; it is kept as token_totals.
//   - A failed inference call is a codex.api_request carrying error.message,
//     logged at INFO, so severity alone never marks it.
//   - codex.turn.cost_microusd carries conversation.id and is reported in
//     micro-USD: the client's own estimate, never a charge.
var codexEvents = map[string]rule{
	"codex.conversation_starts": {Kind: KindSessionStart},
	"codex.api_request":         {Kind: KindAPIRequest, ErrorAttr: "error.message"},
	"codex.websocket_request":   {Kind: KindAPIRequest, ErrorAttr: "error.message"},
	"codex.sse_event": {Kind: KindStreamEvent, TokenWhen: [2]string{"event.kind", "response.completed"}, TokenAttrs: map[string]string{
		"input_token_count":       TypeInput,
		"cached_token_count":      TypeCacheRead,
		"cache_write_token_count": TypeCacheCreation,
		"output_token_count":      TypeOutput,
	}},
	"codex.user_prompt":             {Kind: KindUserPrompt},
	"codex.tool_decision":           {Kind: KindToolDecision},
	"codex.tool_result":             {Kind: KindToolResult},
	"codex.turn.token_usage":        {Kind: KindTokenTotals, TypeAttr: "token_type"},
	"codex.conversation.turn.count": {Kind: KindTurn},
	"codex.turn.e2e_duration_ms":    {Kind: KindLatency},
	"codex.api_request.duration_ms": {Kind: KindLatency},
	"codex.turn.cost_microusd":      {Kind: KindCost, Scale: 1e-6},
	"codex.tool.call":               {Kind: KindToolResult},
}

var codexTokenTypes = map[string]string{
	"input": TypeInput, "cached_input": TypeCacheRead, "cache_write_input": TypeCacheCreation,
	"output": TypeOutput, "reasoning": TypeReasoning, "reasoning_output": TypeReasoning, "total": TypeTotal,
}

// genAI is the OpenTelemetry GenAI semantic-conventions vocabulary shared by
// Copilot CLI, OMP, Pi and OpenCode: the token-usage histogram with
// gen_ai.token.type, the operation duration, and the content events.
var genAI = map[string]rule{
	"gen_ai.client.token.usage":                 {Kind: KindTokenUsage, TypeAttr: "gen_ai.token.type"},
	"gen_ai.client.operation.duration":          {Kind: KindLatency},
	"gen_ai.client.inference.operation.details": {Kind: KindAPIRequest},
	"gen_ai.user.message":                       {Kind: KindUserPrompt},
	"gen_ai.content.prompt":                     {Kind: KindUserPrompt},
	"gen_ai.assistant.message":                  {Kind: KindAssistantResponse},
	"gen_ai.content.completion":                 {Kind: KindAssistantResponse},
	"gen_ai.choice":                             {Kind: KindAssistantResponse},
	"gen_ai.tool.message":                       {Kind: KindToolResult},
}

var genAITokenTypes = map[string]string{
	"input": TypeInput, "output": TypeOutput, "cache_read": TypeCacheRead, "cached_input": TypeCacheRead, "cache_creation": TypeCacheCreation,
}

// copilotEvents: GitHub Copilot CLI's own names beside the GenAI ones.
var copilotEvents = map[string]rule{
	"copilot_chat.session.start": {Kind: KindSessionStart},
	"copilot_chat.session.end":   {Kind: KindSessionEnd},
	"copilot_chat.user_prompt":   {Kind: KindUserPrompt},
	"copilot_chat.turn.start":    {Kind: KindTurn},
	"copilot_chat.turn.end":      {Kind: KindTurn},
	"copilot.session.start":      {Kind: KindSessionStart},
	"copilot.session.end":        {Kind: KindSessionEnd},
	"copilot.user_prompt":        {Kind: KindUserPrompt},
	"copilot.api_request":        {Kind: KindAPIRequest},
	"copilot.tool_result":        {Kind: KindToolResult},
}

// ompEvents: Oh My Pi reports one event per agent run and per tool call and
// no session identity, so its records fold into the launch session. A
// completed run is one ask handled, which is what Insights counts as a prompt.
var ompEvents = map[string]rule{
	"pi.omp.agent.run.started":     {Kind: KindTurn},
	"pi.omp.agent.run.completed":   {Kind: KindUserPrompt},
	"pi.omp.agent.run.failed":      {Kind: KindAPIError},
	"pi.omp.llm.request.completed": {Kind: KindAPIRequest},
	"pi.omp.llm.request.failed":    {Kind: KindAPIError},
	"pi.omp.tool.call.completed":   {Kind: KindToolResult},
	"pi.omp.tool.call.failed":      {Kind: KindToolResult},
	"pi.omp.session.started":       {Kind: KindSessionStart},
	"pi.omp.session.ended":         {Kind: KindSessionEnd},
}

// janAgentNames is Jan Agent's vocabulary (janhq/jan
// src-tauri/src/core/agent/otel). Every event carries its full name as the
// OTLP event_name, the event.name attribute and the body, plus session.id and
// prompt.id; a subagent's events add agent.run_id and keep the parent's
// session.id. Every metric is a monotonic sum carrying session.id, model and
// provider (and type for tokens). The other *.count metrics (prompt,
// api_request, tool, compaction, telemetry.dropped) restate the log events and
// stay unmapped, so they are sampled and never folded twice.
var janAgentNames = map[string]rule{
	"jan_agent.user_prompt":     {Kind: KindUserPrompt},
	"jan_agent.api_request":     {Kind: KindAPIRequest},
	"jan_agent.api_error":       {Kind: KindAPIError},
	"jan_agent.tool_result":     {Kind: KindToolResult},
	"jan_agent.tool_decision":   {Kind: KindToolDecision},
	"jan_agent.compaction":      {Kind: KindCompaction},
	"jan_agent.subagent_result": {Kind: KindSubagent},

	"jan_agent.session.count":     {Kind: KindSessionStart},
	"jan_agent.token.usage":       {Kind: KindTokenUsage, TypeAttr: "type"},
	"jan_agent.cost.usage":        {Kind: KindCost},
	"jan_agent.active_time.total": {Kind: KindActiveTime},
	"jan_agent.turn.count":        {Kind: KindTurn},
}

// janAgentTokenTypes: Jan splits the prompt into disjoint input, cache_read
// and cache_write classes (Anthropic-style), so the four fold additively.
var janAgentTokenTypes = map[string]string{
	"input": TypeInput, "output": TypeOutput, "cache_read": TypeCacheRead, "cache_write": TypeCacheCreation,
}

func init() {
	claudeNames, claudeShort := namespaced("claude_code.", claudeShortEvents)
	Register(&Adapter{
		Client:     "claude-code",
		Prefixes:   []string{"claude_code."},
		Names:      merge(claudeNames, claudeMetrics),
		Short:      claudeShort,
		TokenTypes: claudeTokenTypes,
	})
	coworkNames, coworkShort := namespaced("cowork.", claudeShortEvents)
	Register(&Adapter{
		Client:     "claude-cowork",
		Prefixes:   []string{"cowork.", "claude_code."},
		Names:      merge(coworkNames, claudeNames, claudeMetrics),
		Short:      coworkShort,
		TokenTypes: claudeTokenTypes,
	})
	for _, client := range []string{"codex-cli", "codex-app"} {
		Register(&Adapter{
			Client:                 client,
			Prefixes:               []string{"codex."},
			Names:                  codexEvents,
			SessionKeys:            []string{"conversation.id", "session.id", "thread.id", "conversation_id"},
			TokenTypes:             codexTokenTypes,
			InputIncludesCacheRead: true,
		})
	}
	Register(&Adapter{
		Client:      "copilot",
		Prefixes:    []string{"copilot.", "copilot_chat.", "gen_ai."},
		Names:       merge(copilotEvents, genAI),
		SessionKeys: []string{"session.id", "gen_ai.conversation.id", "conversation.id", "copilot.session.id"},
		TokenTypes:  genAITokenTypes,
	})
	Register(&Adapter{
		Client:     "oh-my-pi",
		Prefixes:   []string{"pi.omp.", "omp.", "gen_ai."},
		Names:      merge(ompEvents, genAI),
		TokenTypes: genAITokenTypes,
	})
	Register(&Adapter{
		Client:     "pi",
		Prefixes:   []string{"pi.", "gen_ai."},
		Names:      genAI,
		TokenTypes: genAITokenTypes,
	})
	Register(&Adapter{
		Client:     "opencode",
		Prefixes:   []string{"opencode.", "gen_ai."},
		Names:      genAI,
		TokenTypes: genAITokenTypes,
	})
	// Jan Agent reports prompts, requests and tools as log events; its
	// llm_request (chat) and tool (execute_tool) spans describe the same work,
	// so they are kept as spans and never counted.
	Register(&Adapter{
		Client:        "jan-agent",
		Prefixes:      []string{"jan_agent."},
		Names:         janAgentNames,
		TokenTypes:    janAgentTokenTypes,
		IgnoreSpanOps: true,
	})
}
