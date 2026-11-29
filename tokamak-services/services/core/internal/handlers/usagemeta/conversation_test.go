package usagemeta

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func conversationContext(body string, headers map[string]string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	c.Set("tokamak_raw_request_body", []byte(body))
	return c
}

const harnessUA = "dsh/1.4.0"

// Agents resend the whole history: every turn of one conversation carries
// the same opening turn, so they share one digest, while two conversations
// an agent runs side by side under one key do not. A cache breakpoint that
// moves between turns is not text and changes nothing.
func TestConversationDigestFollowsTheOpeningTurn(t *testing.T) {
	turn1 := `{"system":[{"type":"text","text":"You are a harness.","cache_control":{"type":"ephemeral"}}],
	  "messages":[{"role":"user","content":"Fix ticket A"}]}`
	turn2 := `{"system":[{"type":"text","text":"You are a harness."}],
	  "messages":[{"role":"user","content":[{"type":"text","text":"Fix ticket A","cache_control":{"type":"ephemeral"}}]},
	    {"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]},
	    {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`
	other := `{"system":[{"type":"text","text":"You are a harness."}],
	  "messages":[{"role":"user","content":"Fix ticket B"},{"role":"assistant","content":"on it"},{"role":"user","content":"go on"}]}`

	a1, a2, b := ConversationFromBody([]byte(turn1)), ConversationFromBody([]byte(turn2)), ConversationFromBody([]byte(other))
	if a1.Digest == nil || !bytes.Equal(a1.Digest, a2.Digest) {
		t.Fatal("two turns of one conversation must share a digest")
	}
	if bytes.Equal(a1.Digest, b.Digest) {
		t.Fatal("parallel conversations must not share a digest")
	}
	if a1.MultiTurn || !a2.MultiTurn {
		t.Fatalf("MultiTurn: opening=%v later=%v, want false/true", a1.MultiTurn, a2.MultiTurn)
	}
	if a2.Latest != nil {
		t.Fatal("a tool result is not a person's turn")
	}
	if b.Latest == nil || b.Latest.Text != "go on" || b.Latest.Index != 2 {
		t.Fatalf("Latest = %+v, want the new person's turn", b.Latest)
	}
	if b.First == nil || b.First.Text != "Fix ticket B" || b.First.Index != 0 {
		t.Fatalf("First = %+v", b.First)
	}
}

// Chat sends tool output as role "tool" and Responses as typed items; neither
// is a person's turn. A bare Responses string is one opening turn.
func TestConversationAcrossDialects(t *testing.T) {
	chat := ConversationFromBody([]byte(`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":[{"type":"text","text":"build it"}]},
	  {"role":"assistant","content":null,"tool_calls":[]},{"role":"tool","content":"done"}]}`))
	if chat.First == nil || chat.First.Text != "build it" || !chat.MultiTurn || chat.Latest != nil {
		t.Fatalf("chat = %+v", chat)
	}
	responses := ConversationFromBody([]byte(`{"instructions":"sys","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"review PR"}]},
	  {"type":"function_call","name":"sh"},{"type":"function_call_output","output":"x"},{"type":"message","role":"user","content":[{"type":"input_text","text":"now ship"}]}]}`))
	if responses.First == nil || responses.First.Text != "review PR" || responses.Latest == nil || responses.Latest.Text != "now ship" {
		t.Fatalf("responses = %+v", responses)
	}
	bare := ConversationFromBody([]byte(`{"input":"hello"}`))
	if bare.First == nil || bare.MultiTurn {
		t.Fatalf("bare = %+v", bare)
	}
	if got := ConversationFromBody([]byte(`[1,2]`)); got.Digest != nil {
		t.Fatal("a non-object body has no conversation")
	}
	if got := ConversationFromBody([]byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{}}]}]}`)); got.Digest != nil {
		t.Fatal("a conversation with no user text has no anchor")
	}
}

func TestClipPromptKeepsRunes(t *testing.T) {
	long := strings.Repeat("é", MaxPromptLength)
	got := clipPrompt(long)
	if len(got) > MaxPromptLength || !strings.HasPrefix(long, got) || len(got) == 0 {
		t.Fatalf("clipPrompt length %d", len(got))
	}
}

const continuedTurn = `{"messages":[{"role":"user","content":"Fix ticket A"},{"role":"assistant","content":"ok"},{"role":"user","content":"and B"}]}`

// A labelled client that sent no session id and no launch id gets the
// conversation id on its usage row; a one-shot opening turn does not.
func TestCollectDerivesTheConversationSession(t *testing.T) {
	m := Collect(conversationContext(continuedTurn, map[string]string{"User-Agent": harnessUA}))
	if m.ClientSessionID == nil || !strings.HasPrefix(*m.ClientSessionID, ConversationSessionPrefix) {
		t.Fatalf("ClientSessionID = %v, want a derived conversation id", m.ClientSessionID)
	}
	if _, ok := Label(*m.ClientSessionID, MaxClientSessionIDLength); !ok {
		t.Fatalf("derived id %q is not a valid label", *m.ClientSessionID)
	}
	again := Collect(conversationContext(continuedTurn, map[string]string{"User-Agent": harnessUA}))
	if *again.ClientSessionID != *m.ClientSessionID {
		t.Fatal("the derived id must be stable across requests")
	}
	opening := Collect(conversationContext(`{"messages":[{"role":"user","content":"Fix ticket A"}]}`, map[string]string{"User-Agent": harnessUA}))
	if opening.ClientSessionID != nil {
		t.Fatalf("a one-shot turn must not get a derived session, got %q", *opening.ClientSessionID)
	}
}

// The client's own session id, a launch id, or an unrecognised client each
// keep the derived id off the row: the launch id must keep joining launched
// telemetry, and an unlabelled script is usage, not a session.
func TestCollectNeverDerivesOverStrongerIdentity(t *testing.T) {
	cases := map[string]map[string]string{
		"own session id": {"User-Agent": harnessUA, "X-Session-Id": "agent-session-1"},
		"launch id":      {"User-Agent": harnessUA, LaunchHeader: "launch-1"},
		"unknown client": {"User-Agent": "curl/8.0"},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			m := Collect(conversationContext(continuedTurn, headers))
			if m.ClientSessionID != nil && strings.HasPrefix(*m.ClientSessionID, ConversationSessionPrefix) {
				t.Fatalf("derived %q over a stronger identity", *m.ClientSessionID)
			}
		})
	}
}

// Chat carries the system prompt as a leading message: two conversations with
// the same first ask under different system prompts are different sessions.
func TestConversationDigestIncludesChatSystemMessages(t *testing.T) {
	body := func(system string) []byte {
		return []byte(`{"messages":[{"role":"` + system + `","content":"You are agent ` + system + `"},{"role":"user","content":"Fix ticket A"},{"role":"assistant","content":"ok"}]}`)
	}
	a, b := ConversationFromBody(body("system")), ConversationFromBody(body("developer"))
	if a.Digest == nil || b.Digest == nil || bytes.Equal(a.Digest, b.Digest) {
		t.Fatal("different system prompts must not share a digest")
	}
	if a.First == nil || a.First.Index != 1 {
		t.Fatalf("First = %+v, want the user message after the system message", a.First)
	}
}

// A JSON "\u0000" decodes to a NUL, which PostgreSQL refuses in text: a kept
// prompt never carries one.
func TestClipPromptDropsNUL(t *testing.T) {
	conv := ConversationFromBody([]byte(`{"messages":[{"role":"user","content":"Fix\u0000 it"},{"role":"assistant","content":"ok"},{"role":"user","content":"\u0000"}]}`))
	if conv.First == nil || conv.First.Text != "Fix it" {
		t.Fatalf("First = %+v", conv.First)
	}
	if conv.Latest == nil || conv.Latest.Text != "" {
		t.Fatalf("Latest = %+v, want a turn with no text left", conv.Latest)
	}
}
