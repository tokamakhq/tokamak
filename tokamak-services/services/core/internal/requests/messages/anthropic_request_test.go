package messagesrequests

import (
	"encoding/json"
	"testing"
)

// TestSystemPrompt_IsBestEffort: the routing view never rejects a body. A
// system in an unrecognised shape is read as empty and the bytes still go to
// the provider, which is the party entitled to judge them.
func TestSystemPrompt_IsBestEffort(t *testing.T) {
	for _, raw := range []string{
		`{"model":"m","system":"hello"}`,
		`{"model":"m","system":[{"type":"text","text":"hello"}]}`,
		`{"model":"m","system":{"unexpected":true}}`,
		`{"model":"m","system":42}`,
		`{"model":"m","system":null}`,
	} {
		var req AnthropicMessagesRequest
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if req.Model != "m" {
			t.Fatalf("%s: model must still be read", raw)
		}
	}
	var req AnthropicMessagesRequest
	_ = json.Unmarshal([]byte(`{"model":"m","system":[{"type":"text","text":"first"}]}`), &req)
	if len(req.System.Blocks) != 1 || req.System.Blocks[0].Text != "first" {
		t.Fatalf("blocks: %+v", req.System)
	}
}
