package guardrail

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Header values for X-Tokamak-Guardrail.
const (
	HeaderName      = "X-Tokamak-Guardrail"
	HeaderCountName = "X-Tokamak-Guardrail-Count"
)

// Refusal codes.
const (
	CodeBlocked     = "guardrail_blocked"
	CodeUnavailable = "guardrail_unavailable"
)

// RefusalBody renders a block in the dialect's own error shape. The message
// names the policy, rule, entity and location — never the matched value.
func RefusalBody(d Dialect, policy string, m *Match, stage Stage) (int, []byte) {
	what := "Request"
	if stage == StageOutput {
		what = "Response"
	}
	where := ""
	if m.Path != "" {
		where = " in " + m.Path
	}
	msg := fmt.Sprintf("%s blocked by guardrail %q (rule %q: %s%s).", what, policy, m.RuleID, m.Entity, where)
	detail := map[string]any{"policy": policy, "rule": m.RuleID, "entity": m.Entity, "stage": string(stage)}
	var body map[string]any
	if d == DialectMessages {
		body = map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
			"message": msg, "code": CodeBlocked}, "guardrail": detail}
	} else {
		body = map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error",
			"param": nil, "code": CodeBlocked}, "guardrail": detail}
	}
	b, _ := json.Marshal(body)
	return http.StatusBadRequest, b
}

// UnavailableBody is the fail-closed answer: an outage, not a content refusal.
func UnavailableBody(d Dialect) (int, []byte) {
	msg := "Guardrail screening is temporarily unavailable, so the request was not sent. Retry shortly."
	var body map[string]any
	if d == DialectMessages {
		body = map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": msg, "code": CodeUnavailable}}
	} else {
		body = map[string]any{"error": map[string]any{"message": msg, "type": "api_error", "param": nil, "code": CodeUnavailable}}
	}
	b, _ := json.Marshal(body)
	return http.StatusServiceUnavailable, b
}

// Runtime is one organization's resolved guardrail for one request.
type Runtime struct {
	OrgID    uint
	APIKeyID string
	Policy   *Compiled
	Settings Settings
	FlagOnly bool
	Cloaker  *Cloaker
	sink     func(Event)
}

// AllowsUnscreenedVoice reports whether a request whose audio cannot be
// screened (a Realtime session or call, a file transcription) may be served
// under rt: when no policy applies, when the platform enforces flag_only
// (which observes and never refuses), or when the applying policy allows it
// (Policy.AllowUnscreenedVoice).
func (rt *Runtime) AllowsUnscreenedVoice() bool {
	if rt == nil || rt.FlagOnly {
		return true
	}
	return rt.Policy != nil && rt.Policy.Policy != nil && rt.Policy.Policy.AllowUnscreenedVoice
}

// InputResult is what the input stage decided.
type InputResult struct {
	Decision *Decision
	Body     []byte
	Dialect  Dialect
	Output   *OutputPlan
	Header   string
	Count    int
	Elapsed  time.Duration
}

// Blocked reports a block.
func (r *InputResult) Blocked() bool { return r != nil && r.Decision != nil && r.Decision.Block != nil }

// Input screens a request body. A body that is not a JSON object is returned
// unchanged with no decision (the forward refuses those itself).
func (rt *Runtime) Input(raw []byte, path string, meta EventMeta) *InputResult {
	started := time.Now()
	dialect := DialectForPath(path)
	res := &InputResult{Body: raw, Dialect: dialect, Header: "none"}
	root, err := parseJSON(raw)
	if err != nil || root.kind != 'o' {
		return res
	}
	spans := extractRequest(root)
	d := rt.Policy.Evaluate(spans, EvalOptions{Stage: StageInput, Cloaker: rt.Cloaker,
		MaxScanBytes: rt.Settings.MaxScanBytes, FlagOnly: rt.FlagOnly})
	res.Decision = d
	res.Count = len(d.Matches)
	if d.Truncated && rt.Settings.OnTruncate == OnTruncateBlock && d.Block == nil && !rt.FlagOnly {
		m := Match{RuleID: "scan-budget", RuleType: RuleMaxChars, Entity: "scan_budget", Action: ActionBlock, Stage: StageInput, Score: 1}
		d.Matches = append(d.Matches, m)
		d.Block = &m
		d.Action = ActionBlock
	}
	switch {
	case d.Block != nil:
		res.Header = "blocked"
	case d.Changed() && len(d.Restore) > 0:
		res.Header = "cloaked"
	case d.Changed():
		res.Header = "masked"
	case len(d.Matches) > 0:
		res.Header = "flagged"
	}
	if d.Block == nil {
		res.Body = d.applyToJSON(raw)
		res.Output = rt.outputPlan(dialect, d.Restore, meta)
	}
	res.Elapsed = time.Since(started)
	rt.emit(d.Matches, StageInput, meta, d.Truncated)
	return res
}

// outputPlan is nil when nothing on the way back needs screening.
func (rt *Runtime) outputPlan(dialect Dialect, restore map[string]string, meta EventMeta) *OutputPlan {
	hasOutput := false
	for _, r := range rt.Policy.rules {
		if r.Stage.covers(StageOutput) && r.Type != RuleMaxChars && r.Type != RulePromptInjection {
			hasOutput = true
			break
		}
	}
	restorer := NewRestorer(restore)
	if !hasOutput && restorer == nil {
		return nil
	}
	p := &OutputPlan{restorer: restorer, dialect: dialect, policy: rt.Policy.Policy.Name,
		opt: EvalOptions{Stage: StageOutput, FlagOnly: rt.FlagOnly}, failClosed: rt.Settings.FailMode == FailClosed}
	if hasOutput {
		p.compiled = rt.Policy
	}
	p.onMatches = func(ms []Match) { rt.emit(ms, StageOutput, meta, false) }
	return p
}

// EventMeta is the request context recorded with every match.
type EventMeta struct {
	ExecutionID string
	APIKeyID    string
	UserID      string
	TeamID      int64
	Route       string
	Model       string
	Client      string
}

func (rt *Runtime) emit(ms []Match, stage Stage, meta EventMeta, truncated bool) {
	if rt.sink == nil || (len(ms) == 0 && !truncated) {
		return
	}
	now := time.Now().UTC()
	for _, m := range ms {
		ev := Event{OrganizationID: rt.OrgID, PolicyID: rt.Policy.Policy.ID, PolicyName: rt.Policy.Policy.Name,
			PolicyVersion: rt.Policy.Policy.Version, RulesetVersion: RulesetVersion, RuleID: m.RuleID,
			RuleType: string(m.RuleType), Entity: m.Entity, Stage: string(stage), Action: string(m.Action),
			MatchCount: 1, JSONPath: m.Path, Route: meta.Route, Model: meta.Model, Client: meta.Client,
			ExecutionID: meta.ExecutionID, APIKeyID: meta.APIKeyID, UserID: meta.UserID, TeamID: meta.TeamID,
			Score: m.Score, CreatedAt: now}
		if rt.Settings.LogMatchedContent && m.value != "" {
			ev.Sample = sampleOf(m)
		}
		rt.sink(ev)
	}
	if truncated {
		rt.sink(Event{OrganizationID: rt.OrgID, PolicyID: rt.Policy.Policy.ID, PolicyName: rt.Policy.Policy.Name,
			PolicyVersion: rt.Policy.Policy.Version, RulesetVersion: RulesetVersion, RuleID: "scan-budget",
			RuleType: string(RuleMaxChars), Entity: "scan_truncated", Stage: string(stage), Action: string(ActionFlag),
			MatchCount: 1, Route: meta.Route, Model: meta.Model, ExecutionID: meta.ExecutionID, APIKeyID: meta.APIKeyID,
			UserID: meta.UserID, TeamID: meta.TeamID, CreatedAt: now})
	}
}

// sampleOf is a matched value safe to store: secrets are never kept, other
// values are capped at 256 characters.
func sampleOf(m Match) string {
	if m.RuleType == RuleSecrets {
		return "[secret not stored]"
	}
	v := m.value
	if len(v) > 256 {
		v = v[:clampUTF8(v, 256)] + "…"
	}
	return v
}
