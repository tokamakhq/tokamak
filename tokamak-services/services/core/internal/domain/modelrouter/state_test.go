package modelrouter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractState_ChatKeepsLatestAndTwoEarlierHumanTurns(t *testing.T) {
	body := `{"model":"tokamak/auto","messages":[
		{"role":"system","content":"You are helpful."},
		{"role":"user","content":"first"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"second"},
		{"role":"tool","content":"tool output"},
		{"role":"user","content":[{"type":"text","text":"third"},{"type":"image_url","image_url":{"url":"data:x"}}]},
		{"role":"assistant","content":"sure"},
		{"role":"user","content":"latest ask"}
	]}`
	s := ExtractState(DialectChat, []byte(body))
	require.Equal(t, "latest ask", s.Request)
	require.Equal(t, []string{"second", "third"}, s.EarlierRequests, "oldest first, at most two")
}

func TestExtractState_MessagesSkipsToolResultsAndClientWrappers(t *testing.T) {
	// The shape Claude Code sends mid tool loop: the human turn carries a
	// system-reminder block before the ask; later user turns are tool results
	// with a reminder appended, which are not human turns at all.
	body := `{"model":"tokamak/auto","system":[{"type":"text","text":"You are Claude Code"}],"messages":[
		{"role":"user","content":[
			{"type":"text","text":"<system-reminder>\nCLAUDE.md contents...\n</system-reminder>"},
			{"type":"text","text":"Fix the race in the billing worker"}
		]},
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"t1","content":"file body"},
			{"type":"text","text":"<system-reminder>todo list is empty</system-reminder>"}
		]}
	]}`
	s := ExtractState(DialectMessages, []byte(body))
	require.Equal(t, "Fix the race in the billing worker", s.Request)
	require.Empty(t, s.EarlierRequests)
}

func TestExtractState_ResponsesStringAndItems(t *testing.T) {
	s := ExtractState(DialectResponses, []byte(`{"model":"tokamak/auto","input":"write a haiku"}`))
	require.Equal(t, "write a haiku", s.Request)

	body := `{"model":"tokamak/auto","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd=/repo</environment_context>"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"refactor the parser"}]},
		{"type":"function_call","name":"shell","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"},
		{"role":"user","content":"now add tests"}
	]}`
	s = ExtractState(DialectResponses, []byte(body))
	require.Equal(t, "now add tests", s.Request)
	require.Equal(t, []string{"refactor the parser"}, s.EarlierRequests)
}

func TestExtractState_NoHumanTextOrInvalidBody(t *testing.T) {
	require.True(t, ExtractState(DialectChat, []byte(`not json`)).Empty())
	require.True(t, ExtractState(DialectChat, []byte(`{"messages":[{"role":"assistant","content":"hi"}]}`)).Empty())
	require.True(t, ExtractState(DialectMessages, []byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{}}]}]}`)).Empty())
	require.True(t, ExtractState(DialectResponses, []byte(`{"input":[{"type":"function_call_output","output":"x"}]}`)).Empty())
}

func TestExtractState_TruncatesLongTurns(t *testing.T) {
	long := "HEAD" + strings.Repeat("x", 10000) + "TAIL"
	msgs := []map[string]any{
		{"role": "user", "content": strings.Repeat("e", 2000)},
		{"role": "user", "content": long},
	}
	raw, _ := json.Marshal(map[string]any{"messages": msgs})
	s := ExtractState(DialectChat, raw)
	require.LessOrEqual(t, len([]rune(s.Request)), maxRequestRunes)
	require.True(t, strings.HasPrefix(s.Request, "HEAD"))
	require.True(t, strings.HasSuffix(s.Request, "TAIL"), "the tail of a long ask usually restates it")
	require.Len(t, s.EarlierRequests, 1)
	require.Len(t, []rune(s.EarlierRequests[0]), maxEarlierRunes)
}

func TestTierQuestion_KeepsTierOrderInCriteria(t *testing.T) {
	q := TierQuestion([]Tier{
		{Name: "zeta", Description: "cheap"},
		{Name: "alpha", Description: "strong"},
	})
	raw, err := json.Marshal(q)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"choice","instructions":`+mustJSON(tierInstructions)+`,"criteria":{"zeta":"cheap","alpha":"strong"}}`, string(raw))
	require.Less(t, strings.Index(string(raw), `"zeta"`), strings.Index(string(raw), `"alpha"`),
		"criteria are written cheapest first, not alphabetically")
}

func mustJSON(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
