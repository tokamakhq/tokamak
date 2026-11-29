package capture

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

func encodeB64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// trajectoryMeta is the `_tokamak` block every exported trajectory carries:
// the union of what the published agent datasets carry (docs §7).
func trajectoryMeta(tr Trajectory) map[string]any {
	se := tr.Session
	var prompt, completion, cached int
	models := map[string]bool{}
	for _, s := range tr.Steps {
		prompt += s.PromptTokens
		completion += s.CompletionTokens
		cached += s.CachedTokens
		if s.Model != "" {
			models[s.Model] = true
		}
	}
	exit := ""
	if len(tr.Steps) > 0 {
		exit = exitReason(tr.Steps[len(tr.Steps)-1])
	}
	m := map[string]any{
		"trajectory_id": se.SessionKey, "session_key": se.SessionKey, "user_id": se.UserID, "client": se.ClientName,
		"models": sortedKeys(models), "started_at": se.FirstAt, "ended_at": se.LastAt, "n_steps": len(tr.Steps),
		"total_prompt_tokens": prompt, "total_completion_tokens": completion, "total_cached_tokens": cached,
		"cost_usd": se.CostUSD, "exit_reason": exit, "tags": nonNilTags(se.Tags), "labels": nonNilTags(se.Labels),
		"resolved": se.Resolved, "reward": se.Reward, "label_source": se.LabelSource, "label_time": se.LabelTime,
	}
	if tr.Annotation != nil {
		m["annotation"] = tr.Annotation
	}
	return m
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ── ATIF v1.8 (lossless default) ────────────────────────────────────────────

func toATIF(tr Trajectory, stripSystem bool) map[string]any {
	var steps []any
	var tools []any
	model := ""
	id := 0
	next := func() int { id++; return id }
	pendingCalls := map[string]bool{}
	for _, s := range tr.Steps {
		if model == "" {
			model = s.Model
		}
		if tools == nil && len(s.Tools) > 0 {
			tools = s.Tools
		}
		if s.System != "" && !stripSystem {
			st := map[string]any{"step_id": next(), "timestamp": s.Timestamp, "source": "system", "message": s.System}
			if s.Compacted {
				st["extra"] = map[string]any{"context_management": map[string]any{"type": "compaction", "boundary": "replace"}}
			}
			steps = append(steps, st)
		} else if s.Compacted {
			steps = append(steps, map[string]any{"step_id": next(), "timestamp": s.Timestamp, "source": "system", "message": "",
				"extra": map[string]any{"context_management": map[string]any{"type": "compaction", "boundary": "replace"}}})
		}
		var results []any
		for _, in := range s.NewInput {
			if in.Role == "tool" {
				results = append(results, map[string]any{"source_call_id": in.ToolCallID, "content": textOf(in.Content), "is_error": in.IsError})
				delete(pendingCalls, in.ToolCallID)
				continue
			}
			steps = append(steps, map[string]any{"step_id": next(), "timestamp": s.Timestamp, "source": "user", "message": in.Content})
		}
		if len(results) > 0 {
			// Observations belong to the agent step that made the calls; ATIF
			// attaches them there. Find the last agent step.
			for i := len(steps) - 1; i >= 0; i-- {
				if st, ok := steps[i].(map[string]any); ok && st["source"] == "agent" {
					obs, _ := st["observation"].(map[string]any)
					if obs == nil {
						obs = map[string]any{"results": []any{}}
					}
					obs["results"] = append(obs["results"].([]any), results...)
					st["observation"] = obs
					break
				}
			}
		}
		if s.Response == nil {
			continue
		}
		var calls []any
		for _, tc := range s.Response.ToolCalls {
			var args any
			if json.Unmarshal([]byte(tc.Function.Arguments), &args) != nil {
				args = tc.Function.Arguments
			}
			calls = append(calls, map[string]any{"tool_call_id": tc.ID, "function_name": tc.Function.Name, "arguments": args})
			pendingCalls[tc.ID] = true
		}
		agent := map[string]any{"step_id": next(), "timestamp": s.Timestamp, "source": "agent", "model_name": s.Model,
			"message": s.Response.Content, "llm_call_count": 1,
			"metrics": map[string]any{"prompt_tokens": s.PromptTokens, "completion_tokens": s.CompletionTokens,
				"cached_tokens": s.CachedTokens, "extra": map[string]any{"cache_creation_tokens": s.CacheCreation}},
			"extra": map[string]any{"execution_id": s.ExecutionID, "stop_reason": s.StopReason, "status": s.Status}}
		if s.Response.ReasoningContent != "" {
			agent["reasoning_content"] = s.Response.ReasoningContent
		}
		if len(calls) > 0 {
			agent["tool_calls"] = calls
		}
		steps = append(steps, agent)
	}
	var prompt, completion, cached int
	for _, s := range tr.Steps {
		prompt += s.PromptTokens
		completion += s.CompletionTokens
		cached += s.CachedTokens
	}
	return map[string]any{
		"schema_version": "ATIF-v1.8",
		"session_id":     tr.Session.SessionKey,
		"agent":          map[string]any{"name": tr.Session.ClientName, "model_name": model, "tool_definitions": nonNilSlice(tools)},
		"steps":          nonNilSlice(steps),
		"final_metrics":  map[string]any{"total_prompt_tokens": prompt, "total_completion_tokens": completion, "total_cached_tokens": cached, "total_steps": len(steps)},
		"extra":          map[string]any{"_tokamak": trajectoryMeta(tr)},
	}
}

func nonNilSlice(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

// ── TRL / OpenAI ────────────────────────────────────────────────────────────

// segments splits a trajectory at compaction boundaries: each segment is one
// self-consistent conversation.
func segments(tr Trajectory) [][]Step {
	var out [][]Step
	var cur []Step
	for _, s := range tr.Steps {
		if s.Compacted && len(cur) > 0 {
			out = append(out, cur)
			cur = nil
		}
		cur = append(cur, s)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func conversation(seg []Step, stripSystem bool) ([]Message, []any) {
	var msgs []Message
	var tools []any
	t, f := true, false
	for i, s := range seg {
		if i == 0 && s.System != "" && !stripSystem {
			msgs = append(msgs, Message{Role: "system", Content: s.System, Loss: &f})
		}
		if tools == nil && len(s.Tools) > 0 {
			tools = s.Tools
		}
		for _, in := range s.NewInput {
			in.Loss = &f
			msgs = append(msgs, in)
		}
		if s.Response != nil {
			r := *s.Response
			r.Loss = &t
			msgs = append(msgs, r)
		}
	}
	return msgs, tools
}

// toTRL emits one line per segment: {messages, tools, _tokamak}, with tools
// and tool-call arguments as JSON strings so Arrow never sees a struct union
// across rows.
func toTRL(tr Trajectory, stripSystem bool) []any {
	var lines []any
	for i, seg := range segments(tr) {
		msgs, tools := conversation(seg, stripSystem)
		toolsJSON, _ := json.Marshal(nonNilSlice(tools))
		meta := trajectoryMeta(tr)
		meta["segment"] = i
		lines = append(lines, map[string]any{"messages": msgs, "tools": string(toolsJSON), "_tokamak": meta})
	}
	return lines
}

// ── ShareGPT (legacy, lossy) ────────────────────────────────────────────────

func toShareGPT(tr Trajectory, stripSystem bool) []any {
	var lines []any
	for _, seg := range segments(tr) {
		msgs, tools := conversation(seg, stripSystem)
		var conv []map[string]string
		system := ""
		for _, m := range msgs {
			switch m.Role {
			case "system":
				system = textOf(m.Content)
			case "user":
				conv = append(conv, map[string]string{"from": "human", "value": textOf(m.Content)})
			case "tool":
				conv = append(conv, map[string]string{"from": "tool", "value": "<tool_response>\n" + textOf(m.Content) + "\n</tool_response>"})
			case "assistant":
				var b strings.Builder
				if m.ReasoningContent != "" {
					b.WriteString("<think>\n" + m.ReasoningContent + "\n</think>\n")
				}
				b.WriteString(textOf(m.Content))
				for _, tc := range m.ToolCalls {
					fmt.Fprintf(&b, "\n<tool_call>\n{\"name\": %q, \"arguments\": %s}\n</tool_call>", tc.Function.Name, orJSON(tc.Function.Arguments))
				}
				conv = append(conv, map[string]string{"from": "gpt", "value": b.String()})
			}
		}
		toolsJSON, _ := json.Marshal(nonNilSlice(tools))
		lines = append(lines, map[string]any{"conversations": conv, "system": system, "tools": string(toolsJSON), "_tokamak": trajectoryMeta(tr)})
	}
	return lines
}

func orJSON(s string) string {
	if json.Valid([]byte(s)) {
		return s
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// ── dataset card ────────────────────────────────────────────────────────────

func datasetCard(e *Export) string {
	tags := append([]string{"Tokamak", "agent-trajectories"}, e.Request.Tags...)
	var b strings.Builder
	b.WriteString("---\nlicense: other\ntags:\n")
	for _, t := range tags {
		fmt.Fprintf(&b, "  - %q\n", t)
	}
	size := "n<1K"
	switch {
	case e.Sessions >= 1000000:
		size = "n>1M"
	case e.Sessions >= 100000:
		size = "100K<n<1M"
	case e.Sessions >= 10000:
		size = "10K<n<100K"
	case e.Sessions >= 1000:
		size = "1K<n<10K"
	}
	fmt.Fprintf(&b, "task_categories:\n  - text-generation\nsize_categories:\n  - %s\n", size)
	data := "data/*.jsonl.gz"
	if e.Format == FormatLeRobot {
		data = "data/*/*.parquet"
	}
	fmt.Fprintf(&b, "configs:\n  - config_name: default\n    data_files: %q\n", data)
	creators := "found"
	if e.Request.Annotations {
		creators = "machine-generated"
	}
	fmt.Fprintf(&b, "annotations_creators:\n  - %s\n---\n\n", creators)
	fmt.Fprintf(&b, "# Tokamak capture export %s\n\n", e.ID)
	fmt.Fprintf(&b, "Format **%s**. %d trajectories, %d steps, captured %s → %s.\n\n", e.Format, e.Sessions, e.Steps,
		e.Request.From.Format("2006-01-02"), e.Request.To.Format("2006-01-02"))
	f := e.Request.Filters
	users := fmt.Sprintf("%d selected (all when 0)", len(e.Request.UserIDs))
	if e.SubjectUserID != "" {
		users = "only the requesting member's own requests (scope self)"
	}
	fmt.Fprintf(&b, "## Selection\n\n- tags: %v\n- users: %s\n- resolved only: %v · max turns: %d · max tokens: %d · drop limit exits: %v · one per task: %v · strip system: %v\n- media: %s\n\n",
		e.Request.Tags, users, f.ResolvedOnly, f.MaxTurns, f.MaxTokens, f.DropLimitExits, f.OnePerTask, f.StripEphemeralSystem, e.Request.Media)
	b.WriteString("## Personal and Sensitive Information\n\nRecords were redacted at capture time when the organization's `redact` setting was on " +
		"(regex redactor " + RedactorVersion + ": API keys, tokens, AWS keys, JWTs, private keys → `[REDACTED:<kind>]`). Redaction is best-effort. " +
		"Images are not scrubbed.\n\n")
	b.WriteString("## Who are the source data producers\n\nMembers of the organization using coding agents and API clients through Tokamak, " +
		"with the organization's data capture opt-in on and a recording notice shown at `tokamak launch`.\n\n")
	b.WriteString("## Unavailable fields\n\nToken ids and logprobs (no provider API returns them), per-step environment state, and local tool " +
		"execution bodies beyond what the agent sent back. The data is off-policy from closed models: suitable for SFT, rejection-sampling " +
		"SFT, DPO/KTO pairs and reward models, not PPO/GRPO importance ratios.\n\n")
	b.WriteString("## Files\n\n`manifest.json` is written last and lists every file with its size.\n")
	return b.String()
}
