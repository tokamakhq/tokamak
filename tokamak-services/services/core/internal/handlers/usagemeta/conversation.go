package usagemeta

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/clientidentity"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/sessionrouting"
	middlewares "tokamak/core/internal/middleware"
)

// ConversationSessionPrefix names the session id usagemeta derives for a
// request that carried no session id and no launch id. Agents resend their
// whole history on every turn, so the opening turn (system text and first
// user message) is the same on every request of one conversation and differs
// between conversations an agent runs side by side. The derived id stands in
// for the session id the client did not send; it is a label like every other
// session id here, never authorization, routing or pricing.
const ConversationSessionPrefix = clientsessions.ConversationSessionPrefix

// conversationKeyHexLength keeps the derived id well under
// MaxClientSessionIDLength while leaving 128 bits of the keyed digest.
const conversationKeyHexLength = 32

// MaxPromptLength bounds a request prompt kept for summaries, the same bound
// the telemetry capture applies (client_prompt_captures CHECK).
const MaxPromptLength = 16384

// Turn is one user message of a conversation: its position in the request's
// message list and its text.
type Turn struct {
	Index int
	Text  string
}

// Conversation is what one request body says about the conversation it
// belongs to.
type Conversation struct {
	// Digest is SHA-256 over the opening turn's text; nil when the body has no
	// user text to anchor on.
	Digest []byte
	// MultiTurn reports that the body continues past its first user message,
	// i.e. this is not the conversation's opening request. A one-shot call is
	// never given a derived session: it would make every independent request
	// a session of its own.
	MultiTurn bool
	// First is the conversation's first user message.
	First *Turn
	// Latest is the newest message when it is a person's turn: a user message
	// with text and no tool result. Nil when the newest message is a tool
	// result, an assistant turn or anything else an agent loop produces.
	Latest *Turn
}

type conversationItem struct {
	Role    string          `json:"role"`
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
}

// ConversationFromBody reads the opening and newest turns of an Anthropic
// Messages, OpenAI Chat or OpenAI Responses body without decoding it into a
// request type. A body that is not a JSON object yields the zero value.
func ConversationFromBody(raw []byte) Conversation {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if open, err := dec.Token(); err != nil {
		return Conversation{}
	} else if d, ok := open.(json.Delim); !ok || d != '{' {
		return Conversation{}
	}
	var system string
	var items []conversationItem
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return Conversation{}
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return Conversation{}
		}
		switch key {
		case "system", "instructions":
			system = textOf(value)
		case "messages", "input":
			items = conversationItems(value)
		}
	}
	return conversationOf(system, items)
}

func conversationItems(value json.RawMessage) []conversationItem {
	var s string
	if json.Unmarshal(value, &s) == nil {
		// Responses accepts a bare string as the whole input: one user turn.
		return []conversationItem{{Role: "user", Content: value}}
	}
	var items []conversationItem
	if json.Unmarshal(value, &items) != nil {
		return nil
	}
	return items
}

func conversationOf(system string, items []conversationItem) Conversation {
	var out Conversation
	first := -1
	// Chat (and Responses item lists) carry the system prompt as leading
	// system/developer messages rather than a top-level key; they belong to
	// the opening turn as much as Anthropic's `system` does.
	instructions := []string{}
	if system != "" {
		instructions = append(instructions, system)
	}
	for i, it := range items {
		if it.Role == "system" || it.Role == "developer" {
			if text := textOf(it.Content); text != "" {
				instructions = append(instructions, text)
			}
			continue
		}
		if it.Role == "user" && !hasToolResult(it.Content) {
			if text := textOf(it.Content); text != "" {
				first = i
				out.First = &Turn{Index: i, Text: clipPrompt(text)}
				break
			}
		}
	}
	if first < 0 {
		return Conversation{}
	}
	h := sha256.New()
	for _, field := range []string{strings.Join(instructions, "\n"), textOf(items[first].Content)} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		h.Write(n[:])
		h.Write([]byte(field))
	}
	out.Digest = h.Sum(nil)
	out.MultiTurn = first < len(items)-1
	last := len(items) - 1
	if it := items[last]; it.Role == "user" && (it.Type == "" || it.Type == "message") && !hasToolResult(it.Content) {
		if text := textOf(it.Content); text != "" {
			out.Latest = &Turn{Index: last, Text: clipPrompt(text)}
		}
	}
	return out
}

// textOf is the text of a content value: a string as is, or the text parts of
// a content array (Anthropic text blocks, Chat text parts, Responses
// input_text) joined by newlines. Images, cache markers and tool blocks are
// not text and are skipped, so a cache breakpoint moving between turns does
// not change the result.
func textOf(value json.RawMessage) string {
	var s string
	if json.Unmarshal(value, &s) == nil {
		return strings.TrimSpace(s)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(value, &parts) != nil {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "", "text", "input_text", "output_text":
			if t := strings.TrimSpace(p.Text); t != "" {
				texts = append(texts, t)
			}
		}
	}
	return strings.Join(texts, "\n")
}

// hasToolResult reports an Anthropic content array carrying a tool_result
// block: the user message an agent loop sends back, not a person's turn.
func hasToolResult(value json.RawMessage) bool {
	var parts []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(value, &parts) != nil {
		return false
	}
	for _, p := range parts {
		if p.Type == "tool_result" || p.Type == "function_call_output" {
			return true
		}
	}
	return false
}

// clipPrompt drops NUL characters, which a PostgreSQL text column refuses (a
// JSON "\u0000" in a message decodes to one), and truncates at a rune
// boundary: the summariser wants the ask, not the paste.
func clipPrompt(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) <= MaxPromptLength {
		return s
	}
	s = s[:MaxPromptLength]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// conversationMemoKey memoizes ConversationFor per request.
const conversationMemoKey = "tokamak.conversation"

type conversationMemo struct {
	conv      Conversation
	sessionID string
}

// ConversationFor is the conversation of a request that named no session of
// its own: no session id in its headers or body, no launch id, and a client
// label this deployment recognises (an unlabelled SDK or script is usage,
// not a session, as in the reconciler). sessionID is the derived
// ConversationSessionPrefix id, "" when the request is the opening one-shot
// turn or does not qualify. Read at most once per request.
func ConversationFor(c *gin.Context) (conv Conversation, sessionID string) {
	if c == nil {
		return Conversation{}, ""
	}
	if v, ok := c.Get(conversationMemoKey); ok {
		if m, ok := v.(conversationMemo); ok {
			return m.conv, m.sessionID
		}
	}
	memo := conversationMemo{}
	defer func() { c.Set(conversationMemoKey, memo) }()
	if clientSessionOf(c) != "" {
		return Conversation{}, ""
	}
	if _, ok := Label(c.GetHeader(LaunchHeader), MaxLaunchIDLength); ok {
		return Conversation{}, ""
	}
	if name := clientNameOf(c); name == nil || *name == "unknown" {
		return Conversation{}, ""
	}
	raw, ok := middlewares.RawBody(c)
	if !ok {
		return Conversation{}, ""
	}
	memo.conv = ConversationFromBody(raw)
	if memo.conv.MultiTurn {
		if key := sessionrouting.Default().Conversation(memo.conv.Digest); !key.IsZero() {
			memo.sessionID = ConversationSessionPrefix + key.Hex()[:conversationKeyHexLength]
		}
	}
	return memo.conv, memo.sessionID
}

// clientNameOf is the client label Collect stamps: the declared X-Client-Name,
// else the User-Agent's product token, reconciled for clients that share a
// config file. Nil when neither names anything.
func clientNameOf(c *gin.Context) *string {
	ua := c.GetHeader("User-Agent")
	var name *string
	if cn := c.GetHeader("X-Client-Name"); cn != "" {
		normalized := clientidentity.Normalize(cn)
		name = &normalized
	}
	if name == nil || *name == "unknown" {
		if derived := clientidentity.FromUserAgent(ua); derived != "unknown" {
			name = &derived
		}
	} else if reconciled := clientidentity.Reconcile(*name, ua); reconciled != *name {
		name = &reconciled
	}
	return name
}
