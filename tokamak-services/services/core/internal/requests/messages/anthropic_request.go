// Package messagesrequests holds the two facts core reads from an Anthropic
// Messages request in order to route it. Nothing else in the body is decoded:
// the bytes are forwarded to the provider as received.
package messagesrequests

import (
	"encoding/json"
)

// AnthropicMessagesRequest is the routing view of a /v1/messages body.
type AnthropicMessagesRequest struct {
	// Model selects the provider model (required to route).
	Model string `json:"model"`
	// System is read for its first block so the Claude Pool can tell a Claude
	// Code request from any other.
	System AnthropicSystemPrompt `json:"system"`
}

// AnthropicSystemPrompt is a system prompt in either of the dialect's shapes:
// a plain string or an array of content blocks.
type AnthropicSystemPrompt struct {
	Text   string
	Blocks []AnthropicSystemContentBlock
}

// AnthropicSystemContentBlock is one block of an array-shaped system prompt.
type AnthropicSystemContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// UnmarshalJSON accepts both shapes and never fails: this view exists to route,
// not to validate. A `system` in a shape it does not recognise is left empty
// (the pool then simply does not match) and the bytes still go to the provider,
// which is the party entitled to reject them.
func (s *AnthropicSystemPrompt) UnmarshalJSON(data []byte) error {
	s.Text, s.Blocks = "", nil
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		s.Text = str
		return nil
	}
	var blocks []AnthropicSystemContentBlock
	if err := json.Unmarshal(data, &blocks); err == nil {
		s.Blocks = blocks
	}
	return nil
}
