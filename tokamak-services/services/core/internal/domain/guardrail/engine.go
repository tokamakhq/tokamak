package guardrail

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Match is one rule finding. The matched value itself is kept only in memory
// (value) — it is never serialized, logged or stored unless the organization
// turned on matched-content logging, and then only as a redacted sample.
type Match struct {
	RuleID   string   `json:"rule_id"`
	RuleType RuleType `json:"rule_type"`
	Entity   string   `json:"entity"`
	Action   Action   `json:"action"`
	Stage    Stage    `json:"stage"`
	Path     string   `json:"path"`
	Start    int      `json:"start"`
	End      int      `json:"end"`
	Score    float64  `json:"score"`

	value       string
	replacement string
	span        int
}

// Value is the matched text (sandbox and sample use only).
func (m Match) Value() string { return m.value }

type compiledCustom struct {
	CustomEntity
	re *regexp.Regexp
}

type compiledRule struct {
	*Rule
	entities  map[string]bool
	custom    []compiledCustom
	patterns  []*regexp.Regexp
	keywordRe *regexp.Regexp
	exclude   map[string]bool
}

// Compiled is a policy ready to evaluate. It is immutable and safe to share.
type Compiled struct {
	Policy  *Policy
	rules   []*compiledRule
	secrets *secretEngine
}

// Compile prepares a normalized policy.
func Compile(p *Policy) (*Compiled, error) {
	c := &Compiled{Policy: p}
	needSecrets := false
	for i := range p.Rules {
		r := &p.Rules[i]
		if !r.Enabled {
			continue
		}
		cr := &compiledRule{Rule: r, entities: map[string]bool{}, exclude: map[string]bool{}}
		for _, e := range r.Entities {
			cr.entities[e] = true
		}
		for _, ce := range r.Custom {
			re, err := regexp.Compile(ce.Pattern)
			if err != nil {
				return nil, invalid("custom entity %s: %v", ce.Name, err)
			}
			cr.custom = append(cr.custom, compiledCustom{CustomEntity: ce, re: re})
		}
		for _, pat := range r.Patterns {
			re, err := regexp.Compile(pat)
			if err != nil {
				return nil, invalid("pattern %q: %v", pat, err)
			}
			cr.patterns = append(cr.patterns, re)
		}
		if len(r.Words) > 0 {
			quoted := make([]string, len(r.Words))
			for i, w := range r.Words {
				quoted[i] = regexp.QuoteMeta(w)
			}
			// longest first so leftmost-first alternation prefers the longer word
			sort.Slice(quoted, func(a, b int) bool { return len(quoted[a]) > len(quoted[b]) })
			re, err := regexp.Compile(`(?i)(?:` + strings.Join(quoted, "|") + `)`)
			if err != nil {
				return nil, invalid("keywords: %v", err)
			}
			cr.keywordRe = re
		}
		for _, x := range r.Exclude {
			cr.exclude[x] = true
		}
		if r.Type == RuleSecrets {
			needSecrets = true
		}
		c.rules = append(c.rules, cr)
	}
	if needSecrets {
		eng, err := loadSecrets()
		if err != nil {
			return nil, err
		}
		c.secrets = eng
	}
	return c, nil
}

// EvalOptions tune one evaluation.
type EvalOptions struct {
	Stage        Stage
	Cloaker      *Cloaker
	MaxScanBytes int
	// FlagOnly downgrades every enforcing action to flag (platform incident
	// switch); matches are still recorded.
	FlagOnly bool
}

// Decision is the outcome of evaluating one request or response.
type Decision struct {
	Action    Action
	Matches   []Match
	Block     *Match
	Truncated bool
	// per span: rewritten text when any edit applies
	rewritten map[int]string
	// stand-in -> original, for restoring cloaked values in the answer
	Restore map[string]string
	spans   []Span
}

// Changed reports whether any span was rewritten.
func (d *Decision) Changed() bool { return d != nil && len(d.rewritten) > 0 }

func editPriority(a Action) int {
	switch a {
	case ActionMask:
		return 2
	case ActionCloak:
		return 1
	default:
		// values not listed above need no handling here
	}
	return 0
}

// Evaluate runs the compiled policy over spans.
func (c *Compiled) Evaluate(spans []Span, opt EvalOptions) *Decision {
	d := &Decision{spans: spans, rewritten: map[int]string{}}
	if c == nil {
		return d
	}
	// scan budget: newest spans first
	included := make([]bool, len(spans))
	budget := opt.MaxScanBytes
	used := 0
	for i := len(spans) - 1; i >= 0; i-- {
		if budget > 0 && used+len(spans[i].Text) > budget {
			d.Truncated = true
			continue
		}
		used += len(spans[i].Text)
		included[i] = true
	}
	totalRunes := 0
	for i, sp := range spans {
		if !included[i] {
			continue
		}
		totalRunes += utf8.RuneCountInString(sp.Text)
		lower := asciiLower(sp.Text)
		for _, r := range c.rules {
			if !r.Stage.covers(opt.Stage) {
				continue
			}
			for _, h := range c.detect(r, sp, lower, opt.Stage) {
				m := Match{RuleID: r.ID, RuleType: r.Type, Entity: h.entity, Stage: opt.Stage, Path: sp.Path,
					Start: h.start, End: h.end, Score: h.score, value: sp.Text[h.start:h.end], span: i}
				m.Action = c.effectiveAction(r, h.entity, sp, opt)
				if m.Action == "" {
					continue
				}
				m.replacement = maskTag(r, h)
				d.Matches = append(d.Matches, m)
			}
		}
	}
	for _, r := range c.rules {
		if r.Type == RuleMaxChars && r.Stage.covers(opt.Stage) && totalRunes > r.Limit {
			a := ActionBlock
			if opt.FlagOnly {
				a = ActionFlag
			}
			d.Matches = append(d.Matches, Match{RuleID: r.ID, RuleType: r.Type, Entity: "size", Action: a, Stage: opt.Stage,
				Score: 1, span: -1})
		}
	}
	c.finish(d, opt)
	return d
}

func (c *Compiled) detect(r *compiledRule, sp Span, lower string, stage Stage) []hit {
	text := sp.Text
	switch r.Type {
	case RuleSecrets:
		if c.secrets == nil {
			return nil
		}
		return c.secrets.detect(text, lower, r.exclude)
	case RulePII:
		var out []hit
		for _, h := range detectPII(text, lower, r.entities) {
			if h.score >= r.Threshold {
				out = append(out, h)
			}
		}
		for _, ce := range r.custom {
			for _, m := range ce.re.FindAllStringIndex(text, -1) {
				if m[1] == m[0] {
					continue
				}
				if ce.Checksum == "luhn" && !luhnValid(onlyDigits(text[m[0]:m[1]])) {
					continue
				}
				out = append(out, hit{start: m[0], end: m[1], entity: ce.Name, score: 0.9, ruleType: RulePII})
			}
		}
		return out
	case RuleKeyword:
		var out []hit
		for _, m := range r.keywordRe.FindAllStringIndex(text, -1) {
			if r.WholeWord && !wordBounded(text, m[0], m[1]) {
				continue
			}
			out = append(out, hit{start: m[0], end: m[1], entity: strings.ToLower(text[m[0]:m[1]]), score: 1, ruleType: RuleKeyword})
		}
		return out
	case RuleRegex:
		var out []hit
		for _, re := range r.patterns {
			for _, m := range re.FindAllStringIndex(text, -1) {
				if m[1] > m[0] {
					out = append(out, hit{start: m[0], end: m[1], entity: "pattern", score: 1, ruleType: RuleRegex})
				}
			}
		}
		return out
	case RulePromptInjection:
		if stage != StageInput {
			return nil
		}
		if r.Segments != SegmentsAll && sp.Trust != TrustTool && (sp.Trust != TrustUser || !sp.Latest) {
			return nil
		}
		return detectInjection(text)
	default:
		// values not listed above need no handling here
	}
	return nil
}

func wordBounded(s string, start, end int) bool {
	if start > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:start])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return false
		}
	}
	if end < len(s) {
		r, _ := utf8.DecodeRuneInString(s[end:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return false
		}
	}
	return true
}

func maskTag(r *compiledRule, h hit) string {
	switch r.Type {
	case RuleSecrets:
		return "[" + strings.ToUpper(strings.ReplaceAll(h.entity, "-", "_")) + "]"
	case RulePII:
		for _, ce := range r.custom {
			if ce.Name == h.entity {
				if ce.MaskWith != "" {
					return ce.MaskWith
				}
				return "[" + strings.ToUpper(ce.Name) + "]"
			}
		}
		return entityTag(h.entity)
	default:
		// values not listed above need no handling here
	}
	if r.MaskWith != "" {
		return r.MaskWith
	}
	return "[REDACTED]"
}

func (c *Compiled) effectiveAction(r *compiledRule, entity string, sp Span, opt EvalOptions) Action {
	a := r.Action
	if r.Type == RulePII {
		a = r.actionFor(entity)
	}
	if a == ActionBlock && r.BlockScope == BlockScopeLatest && !sp.Latest {
		a = ActionFlag
	}
	if a == ActionCloak {
		info, builtin := entityCatalog[entity]
		switch {
		case opt.Stage == StageOutput:
			// Cloak screens what leaves for the provider; on the way back it
			// restores, and the organization's own data in the answer is not a
			// finding (it would only count the values just restored).
			return ""
		case !builtin || !info.Cloakable || opt.Cloaker == nil:
			a = ActionMask
		}
	}
	if opt.FlagOnly {
		a = ActionFlag
	}
	return a
}

// finish resolves overlaps, assigns stand-ins and builds rewritten spans.
func (c *Compiled) finish(d *Decision, opt EvalOptions) {
	// overall action and the first block
	for i := range d.Matches {
		m := &d.Matches[i]
		d.Action = Stricter(d.Action, m.Action)
		if m.Action == ActionBlock && d.Block == nil {
			mm := *m
			d.Block = &mm
		}
	}
	if d.Action == ActionBlock {
		return
	}
	// stand-ins, with collision fallback to mask
	owner := map[string]string{}
	collided := map[string]bool{}
	for i := range d.Matches {
		m := &d.Matches[i]
		if m.Action != ActionCloak {
			continue
		}
		s, ok := opt.Cloaker.StandIn(m.Entity, m.value)
		if !ok {
			m.Action = ActionMask
			continue
		}
		key := normalizeForCloak(m.Entity, m.value)
		if prev, seen := owner[s]; seen && prev != key {
			collided[s] = true
		}
		owner[s] = key
		m.replacement = s
	}
	restore := map[string]string{}
	for i := range d.Matches {
		m := &d.Matches[i]
		if m.Action == ActionCloak && collided[m.replacement] {
			m.Action = ActionMask
			m.replacement = entityTag(m.Entity)
		}
		if m.Action == ActionCloak {
			restore[m.replacement] = m.value
		}
	}
	if len(restore) > 0 {
		d.Restore = restore
	}
	// edits per span, non-overlapping
	bySpan := map[int][]*Match{}
	for i := range d.Matches {
		m := &d.Matches[i]
		if (m.Action == ActionMask || m.Action == ActionCloak) && m.span >= 0 {
			bySpan[m.span] = append(bySpan[m.span], m)
		}
	}
	for idx, ms := range bySpan {
		kept := resolveOverlaps(ms)
		if len(kept) == 0 {
			continue
		}
		d.rewritten[idx] = applyReplacements(d.spans[idx].Text, kept)
	}
}

// resolveOverlaps keeps a non-overlapping set, preferring mask over cloak and
// then the longer match.
func resolveOverlaps(ms []*Match) []*Match {
	sort.Slice(ms, func(a, b int) bool {
		if ms[a].Start != ms[b].Start {
			return ms[a].Start < ms[b].Start
		}
		return ms[a].End > ms[b].End
	})
	var kept []*Match
	for _, m := range ms {
		if n := len(kept); n > 0 && m.Start < kept[n-1].End {
			last := kept[n-1]
			better := editPriority(m.Action) > editPriority(last.Action) ||
				(editPriority(m.Action) == editPriority(last.Action) && m.End-m.Start > last.End-last.Start)
			if better && (n < 2 || m.Start >= kept[n-2].End) {
				kept[n-1] = m
			}
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

func applyReplacements(text string, kept []*Match) string {
	var b strings.Builder
	prev := 0
	for _, m := range kept {
		b.WriteString(text[prev:m.Start])
		b.WriteString(m.replacement)
		prev = m.End
	}
	b.WriteString(text[prev:])
	return b.String()
}

// RewrittenText returns the rewritten text of span i (or the original).
func (d *Decision) RewrittenText(i int) string {
	if s, ok := d.rewritten[i]; ok {
		return s
	}
	return d.spans[i].Text
}

// applyToJSON splices every rewritten span back into raw.
func (d *Decision) applyToJSON(raw []byte) []byte {
	if !d.Changed() {
		return raw
	}
	edits := make([]tokenEdit, 0, len(d.rewritten))
	for i, s := range d.rewritten {
		n := d.spans[i].node
		if n == nil {
			continue
		}
		edits = append(edits, tokenEdit{start: n.start, end: n.end, value: s})
	}
	return applyTokenEdits(raw, edits)
}

// Restorer replaces stand-ins with the real values in answer text.
type Restorer struct {
	r      *strings.Replacer
	maxLen int
	n      int
}

// NewRestorer builds a restorer for a request's stand-ins (nil when none).
func NewRestorer(restore map[string]string) *Restorer {
	if len(restore) == 0 {
		return nil
	}
	pairs := make([]string, 0, 2*len(restore))
	max := 0
	for s, v := range restore {
		pairs = append(pairs, s, v)
		if len(s) > max {
			max = len(s)
		}
	}
	return &Restorer{r: strings.NewReplacer(pairs...), maxLen: max, n: len(restore)}
}

// Apply restores every stand-in in s.
func (r *Restorer) Apply(s string) string {
	if r == nil {
		return s
	}
	return r.r.Replace(s)
}
