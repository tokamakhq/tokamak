package capture

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func env(t *testing.T, dialect, body, final string) map[string]any {
	t.Helper()
	var b, f any
	require.NoError(t, json.Unmarshal([]byte(body), &b))
	require.NoError(t, json.Unmarshal([]byte(final), &f))
	return map[string]any{"execution_id": "x", "routing": map[string]any{"dialect": dialect, "model_requested": "m"},
		"request": map[string]any{"body": b}, "response": map[string]any{"final": f, "status": 200},
		"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 4}}
}

func TestStepsFromOpenAIChat(t *testing.T) {
	e1 := env(t, DialectOpenAIChat,
		`{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"list files"}],"tools":[{"type":"function","function":{"name":"ls"}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
	e2 := env(t, DialectOpenAIChat,
		`{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"list files"},{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"a.go"}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"a.go"},"finish_reason":"stop"}]}`)
	steps := StepsFrom([]map[string]any{e1, e2})
	require.Len(t, steps, 2)
	require.Equal(t, "be brief", steps[0].System)
	require.Equal(t, "tool_calls", steps[0].StopReason)
	require.Len(t, steps[0].Response.ToolCalls, 1)
	require.False(t, steps[1].Compacted)
	require.Len(t, steps[1].NewInput, 1)
	require.Equal(t, "tool", steps[1].NewInput[0].Role)
	require.Equal(t, "c1", steps[1].NewInput[0].ToolCallID)
}

func TestStepsFromResponses(t *testing.T) {
	e := env(t, DialectOpenAIResponses,
		`{"instructions":"sys","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[{"type":"function","name":"run","parameters":{}}]}`,
		`{"status":"completed","output":[{"type":"reasoning","summary":[{"text":"think"}]},{"type":"function_call","call_id":"f1","name":"run","arguments":"{\"a\":1}"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
	steps := StepsFrom([]map[string]any{e})
	require.Equal(t, "sys", steps[0].System)
	require.Equal(t, "hi", steps[0].NewInput[0].Content)
	require.Equal(t, "ok", steps[0].Response.Content)
	require.Equal(t, "think", steps[0].Response.ReasoningContent)
	require.Equal(t, "run", steps[0].Response.ToolCalls[0].Function.Name)
	require.Equal(t, "run", steps[0].Tools[0].(map[string]any)["function"].(map[string]any)["name"])
}

func TestCompactionIsDetectedAndSegmented(t *testing.T) {
	e1 := env(t, DialectAnthropicMessages, `{"system":"s","messages":[{"role":"user","content":"one"}]}`, `{"content":[{"type":"text","text":"a"}]}`)
	e2 := env(t, DialectAnthropicMessages, `{"system":"s","messages":[{"role":"user","content":"summary of before"},{"role":"user","content":"two"}]}`, `{"content":[{"type":"text","text":"b"}]}`)
	steps := StepsFrom([]map[string]any{e1, e2})
	require.True(t, steps[1].Compacted)
	tr := Trajectory{Steps: steps}
	require.Len(t, segments(tr), 2)
	atif := toATIF(tr, false)
	var compactions int
	for _, s := range atif["steps"].([]any) {
		if extra, ok := s.(map[string]any)["extra"].(map[string]any); ok && extra["context_management"] != nil {
			compactions++
		}
	}
	require.Equal(t, 1, compactions)
}

// A client that resends an assistant turn different from what the model
// produced (thinking dropped, a tool call the model never made) is not a
// compaction: continuity is judged on the user side.
func TestEditedAssistantHistoryIsNotACompaction(t *testing.T) {
	e1 := env(t, DialectAnthropicMessages, `{"system":"s","messages":[{"role":"user","content":"one"}]}`, `{"content":[{"type":"text","text":"a"}]}`)
	e2 := env(t, DialectAnthropicMessages, `{"system":"s","messages":[{"role":"user","content":"one"},{"role":"assistant","content":[{"type":"text","text":"a (edited)"},{"type":"tool_use","id":"t","name":"x","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`, `{"content":[{"type":"text","text":"b"}]}`)
	steps := StepsFrom([]map[string]any{e1, e2})
	require.False(t, steps[1].Compacted)
	require.Len(t, steps[1].NewInput, 1)
	require.Equal(t, "tool", steps[1].NewInput[0].Role)
	require.Empty(t, steps[1].System, "the system prompt is emitted once")
}
