package clienttelemetry

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"

	common "go.opentelemetry.io/proto/otlp/common/v1"
)

// rule is one vocabulary entry: what a name means and, for a metric whose
// meaning depends on a type attribute (token class, lines added/removed),
// which attribute carries it.
type rule struct {
	Kind Kind
	// TypeAttr names the record attribute whose value selects the class;
	// "" for kinds without one. The value is folded onto the canonical
	// Type* constants through Adapter.TokenTypes and stored as Attrs["type"].
	TypeAttr string
	// TokenAttrs, on a log rule, names the attributes carrying one
	// response's token counts and the canonical class each one adds to the
	// session. Only a record whose TokenWhen[0] attribute equals TokenWhen[1]
	// carries them. The counts reach the session fold only (Event.Tokens);
	// they are never stored as attributes.
	TokenAttrs map[string]string
	TokenWhen  [2]string
	// ErrorAttr, on a log rule, names an attribute present only when the
	// operation failed; such a record is an api_error rather than its rule's
	// kind (Codex logs a failed call as codex.api_request with error.message).
	ErrorAttr string
	// Scale multiplies a metric point before it folds (Codex reports cost in
	// micro-USD). Zero means 1.
	Scale float64
}

// Adapter is one client's vocabulary: which namespaces it writes, what its
// names mean, how it spells its session identity and its token classes, and
// where it puts prompt text when content capture is on.
//
// Every adapter is a TABLE. The parser is the only code that reads one, and
// it reads every adapter the same way, so supporting a new client is one
// more table in adapters.go plus a launcher, never a new code path.
type Adapter struct {
	// Client is the clientidentity label this adapter serves.
	Client string
	// Prefixes are the namespaces this client writes. A name inside one is
	// stored verbatim even when no rule maps it (Kind unknown, so the
	// vocabulary sampler can show it); a name outside every registered
	// namespace is stored as "other".
	Prefixes []string
	// Names maps a full record name to its rule.
	Names map[string]rule
	// Short maps a bare event name to its full name. Claude Code (and
	// Cowork) write `user_prompt` into event.name and the namespaced form
	// into the body; the short form is what most records carry.
	Short map[string]string
	// SessionKeys is the identity chain, tried on the record's attributes
	// and then on the resource, in order. Nil means DefaultSessionKeys.
	SessionKeys []string
	// TokenTypes maps the client's type spellings onto the canonical ones.
	// Unlisted spellings are kept as they are (bounded, label-shaped).
	TokenTypes map[string]string
	// PromptAttrs are the attribute keys carrying prompt text on a
	// user_prompt record. Nil means DefaultPromptAttrs.
	PromptAttrs []string
	// InputIncludesCacheRead: the client's input count already contains its
	// cache reads (OpenAI-style), so cache reads are subtracted from it to
	// keep the folded classes disjoint, as Anthropic-style clients report them.
	InputIncludesCacheRead bool
	// IgnoreSpanOps classifies every span of this client as KindSpan,
	// whatever its gen_ai.operation.name says. It is for a client whose log
	// events already report its prompts, requests and tool runs: its chat and
	// execute_tool spans would count each of them a second time when someone
	// runs it by hand with traces on. The zero value keeps classification by
	// operation, which a traces-only client (OpenCode) depends on. Only the
	// kind changes: the span's operation is still stored.
	IgnoreSpanOps bool
}

// DefaultSessionKeys is the identity chain a client without an override
// gets: the OTel session convention, then the conversation conventions.
var DefaultSessionKeys = []string{"session.id", "conversation.id", "gen_ai.conversation.id", "thread.id", "session_id", "conversation_id"}

// DefaultPromptAttrs: the bare `prompt` attribute (Claude Code, Cowork,
// Codex) and the GenAI content-capture message list (Copilot).
var DefaultPromptAttrs = []string{"prompt", "gen_ai.input.messages", "gen_ai.prompt"}

// LaunchSessionPrefix names the fallback session of a client that reported
// no session identity at all: everything one `tokamak launch` process
// exported folds into `launch:<launch id>`, and the reconciler builds the
// request side's launch session under the same id, so the two meet.
const LaunchSessionPrefix = "launch:"

// launchAttrs are the attribute keys the launcher's OTEL_RESOURCE_ATTRIBUTES
// (and a client that copies it onto records) carry the launch id under.
var launchAttrs = []string{"tokamak.launch.id", "tokamak.launch_id"}

// requestRefAttrs are the keys a client records the request id it saw on
// the response under; promptIDAttrs the keys naming the prompt a record
// belongs to.
var (
	requestRefAttrs = []string{"request_id", "request.id", "api_request.request_id", "gen_ai.response.id", "response.id", "response_id", "http.response.header.request-id", "x-request-id"}
	promptIDAttrs   = []string{"prompt.id", "prompt_id", "turn.id", "codex.turn.id", "gen_ai.turn.id"}
)

// genericTokenTypes folds every spelling seen across clients and the GenAI
// conventions onto the canonical classes.
var genericTokenTypes = map[string]string{
	"input": TypeInput, "prompt": TypeInput, "input_tokens": TypeInput,
	"output": TypeOutput, "completion": TypeOutput, "output_tokens": TypeOutput,
	"cacheRead": TypeCacheRead, "cache_read": TypeCacheRead, "cached_input": TypeCacheRead, "cached": TypeCacheRead, "input_cache_read": TypeCacheRead,
	"cacheCreation": TypeCacheCreation, "cache_creation": TypeCacheCreation, "cache_write": TypeCacheCreation, "input_cache_creation": TypeCacheCreation,
	"reasoning": TypeReasoning, "total": TypeTotal,
	"added": TypeAdded, "removed": TypeRemoved,
}

var (
	registry = map[string]*Adapter{}
	// generic is the union of every registered table with the default
	// chain: what an unknown or undeclared client is read with.
	generic = &Adapter{Client: "unknown", Names: map[string]rule{}, Short: map[string]string{}, TokenTypes: map[string]string{}}
)

// Register adds an adapter and folds its vocabulary into the generic one.
func Register(a *Adapter) {
	registry[a.Client] = a
	for _, p := range a.Prefixes {
		if !hasString(generic.Prefixes, p) {
			generic.Prefixes = append(generic.Prefixes, p)
		}
	}
	for name, r := range a.Names {
		if _, seen := generic.Names[name]; !seen {
			generic.Names[name] = r
		}
	}
	for short, full := range a.Short {
		if _, seen := generic.Short[short]; !seen {
			generic.Short[short] = full
		}
	}
	for raw, canonical := range a.TokenTypes {
		if _, seen := generic.TokenTypes[raw]; !seen {
			generic.TokenTypes[raw] = canonical
		}
	}
}

// AdapterFor returns the adapter of a clientidentity label, or the generic
// one for a label no table serves.
func AdapterFor(client string) *Adapter {
	if a := registry[client]; a != nil {
		return a
	}
	return generic
}

// Registered lists the adapters, alphabetically by client, for docs and tests.
func Registered() []*Adapter {
	out := make([]*Adapter, 0, len(registry))
	for _, a := range registry {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Client < out[j].Client })
	return out
}

// lookup finds a rule for a full name in this adapter, then in the generic
// union (a Cowork export carrying claude_code.* metrics, a Copilot build
// using GenAI names).
func (a *Adapter) lookup(name string) (rule, bool) {
	if r, ok := a.Names[name]; ok {
		return r, true
	}
	if r, ok := generic.Names[name]; ok {
		return r, true
	}
	return rule{}, false
}

// known reports whether a name sits inside any registered namespace.
func (a *Adapter) known(name string) bool {
	if label(name, 96) == "" {
		return false
	}
	for _, p := range a.Prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	for _, p := range generic.Prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Classify resolves the stored name and canonical kind of one record from
// its name candidates, in order. A short name is expanded through this
// adapter's Short table first (a Cowork `user_prompt` is cowork.user_prompt,
// a Claude Code one claude_code.user_prompt), then the generic one. A name
// nobody knows is "other" / unknown.
func (a *Adapter) Classify(candidates ...string) (string, Kind) {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if r, ok := a.lookup(c); ok {
			return c, r.Kind
		}
		if full, ok := a.Short[c]; ok {
			if r, ok := a.lookup(full); ok {
				return full, r.Kind
			}
			return full, KindUnknown
		}
		if full, ok := generic.Short[c]; ok {
			if r, ok := generic.lookup(full); ok {
				return full, r.Kind
			}
			return full, KindUnknown
		}
		if a.known(c) {
			return c, KindUnknown
		}
	}
	return "other", KindUnknown
}

// SpanKind classifies a span by its GenAI operation: an inference call, a
// tool run, an agent turn, or a span the vocabulary does not place.
func SpanKind(operation string) Kind {
	switch operation {
	case "chat", "generate_content", "text_completion", "embeddings":
		return KindAPIRequest
	case "execute_tool":
		return KindToolResult
	case "invoke_agent", "invoke_workflow", "plan":
		return KindTurn
	}
	return KindSpan
}

// Rule is the vocabulary entry for a stored name, if any.
func (a *Adapter) Rule(name string) (rule, bool) {
	return a.lookup(name)
}

// Tokens reads the per-response token breakdown a log record carries under
// its rule's TokenAttrs, keyed by canonical class. Nil when the rule has none,
// the record does not match TokenWhen, or no count parses.
func (a *Adapter) Tokens(r rule, attrs []*common.KeyValue) map[string]int64 {
	if len(r.TokenAttrs) == 0 || attribute(attrs, r.TokenWhen[0]) != r.TokenWhen[1] {
		return nil
	}
	var out map[string]int64
	for key, class := range r.TokenAttrs {
		n, ok := intAttribute(attrs, key)
		if !ok || n <= 0 {
			continue
		}
		if out == nil {
			out = map[string]int64{}
		}
		out[class] += n
	}
	if a.InputIncludesCacheRead && out != nil {
		if input, ok := out[TypeInput]; ok {
			out[TypeInput] = max(input-out[TypeCacheRead], 0)
		}
	}
	return out
}

// TypeOf reads the class attribute a rule names and folds it onto the
// canonical spelling; "" when the record carries none.
func (a *Adapter) TypeOf(r rule, attrs []*common.KeyValue) string {
	if r.TypeAttr == "" {
		return ""
	}
	raw := label(attribute(attrs, r.TypeAttr), 32)
	if raw == "" {
		return ""
	}
	if c, ok := a.TokenTypes[raw]; ok {
		return c
	}
	if c, ok := genericTokenTypes[raw]; ok {
		return c
	}
	return raw
}

// SessionID walks the identity chain: the client's own session or
// conversation id on the record, then on the resource; else the launch
// session; else the SDK's per-process instance id. Bounded and label-shaped
// like every stored identity, and never authorization.
func (a *Adapter) SessionID(attrs, resource []*common.KeyValue, launchID string) string {
	keys := a.SessionKeys
	if keys == nil {
		keys = DefaultSessionKeys
	}
	for _, set := range [][]*common.KeyValue{attrs, resource} {
		for _, k := range keys {
			if id := label(attribute(set, k), MaxSessionIDLength); id != "" {
				return id
			}
		}
	}
	if launchID != "" {
		if id := label(LaunchSessionPrefix+launchID, MaxSessionIDLength); id != "" {
			return id
		}
	}
	return label(attribute(resource, "service.instance.id"), MaxSessionIDLength)
}

// PromptText reads the prompt a user_prompt record carries when the client's
// content switch is on: the bare attribute, or the last user message of a
// GenAI input list. Trimmed and bounded to MaxPromptLength on a rune
// boundary; free text, never label-shaped, and never stored as an attribute.
func (a *Adapter) PromptText(attrs []*common.KeyValue) string {
	keys := a.PromptAttrs
	if keys == nil {
		keys = DefaultPromptAttrs
	}
	for _, k := range keys {
		raw := strings.TrimSpace(attribute(attrs, k))
		// With capture off, Codex and Claude Code still send the attribute
		// holding a placeholder ([REDACTED] / <REDACTED>); it is no prompt.
		if raw == "" || redactionPlaceholder(raw) {
			continue
		}
		if k == "gen_ai.input.messages" {
			raw = lastUserMessage(raw)
			if raw == "" {
				continue
			}
		}
		return boundPrompt(raw)
	}
	return ""
}

func redactionPlaceholder(raw string) bool {
	switch strings.ToUpper(raw) {
	case "[REDACTED]", "<REDACTED>", "REDACTED":
		return true
	}
	return false
}

func boundPrompt(raw string) string {
	if len(raw) > MaxPromptLength {
		cut := MaxPromptLength
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		raw = raw[:cut]
	}
	return raw
}

// lastUserMessage extracts the text of the last user turn from a GenAI
// semantic-conventions message list ([{role, parts:[{type:"text",
// content}]}]) or the older [{role, content}] shape. "" when neither.
func lastUserMessage(raw string) string {
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Parts   []struct {
			Type    string `json:"type"`
			Content string `json:"content"`
			Text    string `json:"text"`
		} `json:"parts"`
	}
	if json.Unmarshal([]byte(raw), &messages) != nil {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != "user" {
			continue
		}
		var texts []string
		for _, p := range m.Parts {
			if p.Type == "" || p.Type == "text" {
				if t := strings.TrimSpace(firstNonEmpty(p.Content, p.Text)); t != "" {
					texts = append(texts, t)
				}
			}
		}
		if len(texts) == 0 && len(m.Content) > 0 {
			var s string
			if json.Unmarshal(m.Content, &s) == nil && strings.TrimSpace(s) != "" {
				texts = append(texts, strings.TrimSpace(s))
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, "\n")
		}
	}
	return ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// launchIDOf is the launch id of an export: the X-Tokamak-Launch-Id header
// the exporter sent, else the resource / record attribute the launcher put
// in OTEL_RESOURCE_ATTRIBUTES.
func launchIDOf(declared string, attrs, resource []*common.KeyValue) string {
	if id := label(declared, MaxLaunchIDLength); id != "" {
		return id
	}
	for _, set := range [][]*common.KeyValue{attrs, resource} {
		for _, k := range launchAttrs {
			if id := label(attribute(set, k), MaxLaunchIDLength); id != "" {
				return id
			}
		}
	}
	return ""
}

func firstLabel(attrs []*common.KeyValue, keys []string, limit int) string {
	for _, k := range keys {
		if v := label(attribute(attrs, k), limit); v != "" {
			return v
		}
	}
	return ""
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// namespaced builds a Names table by prefixing a short-name → rule table,
// and the matching Short table.
func namespaced(prefix string, short map[string]rule) (map[string]rule, map[string]string) {
	names := make(map[string]rule, len(short))
	shorts := make(map[string]string, len(short))
	for s, r := range short {
		names[prefix+s] = r
		shorts[s] = prefix + s
	}
	return names, shorts
}

func merge(tables ...map[string]rule) map[string]rule {
	out := map[string]rule{}
	for _, t := range tables {
		for k, v := range t {
			if _, seen := out[k]; !seen {
				out[k] = v
			}
		}
	}
	return out
}

// CanonicalType folds any client spelling of a token / line class onto the
// canonical one; an unknown spelling is returned unchanged so it can still be
// seen, and "" stays "".
func CanonicalType(raw string) string {
	if c, ok := generic.TokenTypes[raw]; ok {
		return c
	}
	if c, ok := genericTokenTypes[raw]; ok {
		return c
	}
	return raw
}

// KindOf classifies a stored name for a client, for readers that hold rows
// written before Kind existed.
func KindOf(client, name string) Kind {
	_, kind := AdapterFor(client).Classify(name)
	return kind
}
