package modelrouter

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Dialect is the public API family a request arrived on. It decides where the
// conversation lives in the body.
type Dialect string

const (
	DialectChat      Dialect = "chat"      // /v1/chat/completions: messages[]
	DialectMessages  Dialect = "messages"  // /v1/messages: messages[] with content blocks
	DialectResponses Dialect = "responses" // /v1/responses: input (string or items)
)

const (
	// maxRequestRunes bounds the latest request sent to the classifier. Jev's
	// accuracy falls as the state fills with detail the question does not need
	// (docs.typesafe.ai/model-jaggedness), and a pasted file is mostly that:
	// the head says what is being asked, the tail usually repeats the ask.
	maxRequestRunes  = 4000
	requestTailRunes = 1000
	// earlierRequests is how many previous human turns ride along. Without
	// them a short follow-up ("yes, do it") after a hard question classified
	// as the cheapest tier at 0.95 confidence; with two it routed correctly in
	// every case measured in the routing evaluation.
	earlierRequests    = 2
	maxEarlierRunes    = 600
	truncationEllipsis = "\n…\n"
)

// State is what the classifier evaluates: the latest human request and the
// ones before it, oldest first. Tool results, assistant turns, system prompts
// and images are left out on purpose; they describe the conversation, not
// what the person asked for.
type State struct {
	Request         string   `json:"request"`
	EarlierRequests []string `json:"earlier_requests,omitempty"`
}

// Empty reports whether no human text was found at all.
func (s State) Empty() bool { return strings.TrimSpace(s.Request) == "" }

// clientWrapper matches the blocks coding agents inject into user turns on the
// person's behalf — Claude Code's <system-reminder> and local-command echoes,
// Codex's <environment_context> and <user_instructions>. They are large,
// identical across requests and not the ask; a turn that is nothing but these
// is not a human turn.
var clientWrapper = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>` +
	`|<environment_context>.*?</environment_context>` +
	`|<user_instructions>.*?</user_instructions>` +
	`|<local-command-stdout>.*?</local-command-stdout>` +
	`|<local-command-stderr>.*?</local-command-stderr>` +
	`|<local-command-caveat>.*?</local-command-caveat>`)

// ExtractState reads the human-authored turns out of a request body. A body
// that is not valid JSON, or holds no human text, yields an empty State; the
// router then uses the policy's fallback tier.
func ExtractState(dialect Dialect, body []byte) State {
	return stateOf(humanTurnsOf(dialect, body))
}

// humanTurnsOf reads every human turn of a request body, oldest first, whole.
func humanTurnsOf(dialect Dialect, body []byte) []string {
	if dialect == DialectResponses {
		return responsesUserTurns(body)
	}
	return messageUserTurns(body)
}

// stateOf keeps what the classifier reads of the turns: the latest, bounded,
// and the earlierRequests before it.
func stateOf(turns []string) State {
	if len(turns) == 0 {
		return State{}
	}
	state := State{Request: truncateMiddle(turns[len(turns)-1], maxRequestRunes, requestTailRunes)}
	start := len(turns) - 1 - earlierRequests
	if start < 0 {
		start = 0
	}
	for _, t := range turns[start : len(turns)-1] {
		state.EarlierRequests = append(state.EarlierRequests, truncateHead(t, maxEarlierRunes))
	}
	return state
}

type rawMessage struct {
	Role    string          `json:"role"`
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
}

// messageUserTurns covers both Chat Completions and Anthropic Messages: a
// `messages` array whose user entries carry a string or an array of typed
// parts. Only `text` parts count; tool results, images and documents do not.
func messageUserTurns(body []byte) []string {
	var req struct {
		Messages []rawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil
	}
	return humanTurns(req.Messages)
}

// responsesUserTurns reads the Responses `input`: a bare string is one user
// turn; otherwise an array of items where messages carry role and content and
// everything else (function_call_output, reasoning, …) is skipped.
func responsesUserTurns(body []byte) []string {
	var req struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Input) == 0 {
		return nil
	}
	var text string
	if err := json.Unmarshal(req.Input, &text); err == nil {
		if t := humanText(text); t != "" {
			return []string{t}
		}
		return nil
	}
	var items []rawMessage
	if err := json.Unmarshal(req.Input, &items); err != nil {
		return nil
	}
	messages := items[:0]
	for _, it := range items {
		if it.Type == "" || it.Type == "message" {
			messages = append(messages, it)
		}
	}
	return humanTurns(messages)
}

func humanTurns(messages []rawMessage) []string {
	var turns []string
	for _, m := range messages {
		if !strings.EqualFold(m.Role, "user") {
			continue
		}
		if t := humanText(contentText(m.Content)); t != "" {
			turns = append(turns, t)
		}
	}
	return turns
}

// contentText flattens a message content: a string, or the text of every
// `text` / `input_text` part joined by newlines.
func contentText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type != "text" && p.Type != "input_text" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

func humanText(s string) string {
	return strings.TrimSpace(clientWrapper.ReplaceAllString(s, ""))
}

// truncateMiddle keeps the head and the last tailRunes of s within max runes.
func truncateMiddle(s string, max, tailRunes int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	head := max - tailRunes - len([]rune(truncationEllipsis))
	return string(r[:head]) + truncationEllipsis + string(r[len(r)-tailRunes:])
}

func truncateHead(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
