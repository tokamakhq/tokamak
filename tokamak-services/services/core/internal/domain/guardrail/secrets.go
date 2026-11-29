package guardrail

import (
	_ "embed"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pelletier/go-toml/v2"
)

// The secret rules are gitleaks' default ruleset (MIT, vendored unmodified from
// the tag below — see rules/GITLEAKS_LICENSE) parsed by this package's own
// engine, plus Tokamak's additions in tokamakRules. Bumping the tag is an
// ordinary reviewed change; RulesetVersion is recorded on every event.
//
//go:embed rules/gitleaks.toml
var gitleaksTOML []byte

const gitleaksTag = "v8.30.1"

// RulesetVersion identifies the detection ruleset on events and in the UI.
const RulesetVersion = "tokamak-2026.10.1+gitleaks-" + gitleaksTag

type gitleaksFile struct {
	Allowlist  gitleaksAllowlist   `toml:"allowlist"`
	Allowlists []gitleaksAllowlist `toml:"allowlists"`
	Rules      []gitleaksRule      `toml:"rules"`
}

type gitleaksAllowlist struct {
	Condition   string   `toml:"condition"`
	RegexTarget string   `toml:"regexTarget"`
	Regexes     []string `toml:"regexes"`
	Stopwords   []string `toml:"stopwords"`
	Paths       []string `toml:"paths"`
}

type gitleaksRule struct {
	ID          string              `toml:"id"`
	Description string              `toml:"description"`
	Regex       string              `toml:"regex"`
	SecretGroup int                 `toml:"secretGroup"`
	Entropy     float64             `toml:"entropy"`
	Keywords    []string            `toml:"keywords"`
	Path        string              `toml:"path"`
	Allowlists  []gitleaksAllowlist `toml:"allowlists"`
}

type allowlist struct {
	and       bool
	target    string // secret | match | line
	regexes   []*regexp.Regexp
	stopwords []string
}

type secretRule struct {
	id          string
	re          *regexp.Regexp
	secretGroup int
	entropy     float64
	multiline   bool
	// anchored is the rule's regex with its lazy identifier prefix removed and
	// anchored at the keyword: run once per keyword occurrence instead of being
	// searched from every position (the prefix carries no capture group).
	anchored *regexp.Regexp
	// wordStart: the original regex began with \b, which an anchored run at a
	// substring start cannot see; it is checked by hand.
	wordStart bool
	// wideWindow: a multi-line rule whose whole match fits in a few lines.
	wideWindow bool
	// required are lower-cased literals every match contains; a window
	// without all of them cannot match and is skipped.
	required []string
	allow    []allowlist
	tag      string
}

type secretEngine struct {
	rules       []*secretRule
	always      []int // rules with no keywords: run over the whole text
	ac          *acMachine
	kwRules     [][]int // keyword index -> rule indexes
	globalAllow []allowlist
	maxLen      int
}

var (
	secretsOnce sync.Once
	secrets     *secretEngine
	secretsErr  error
)

// loadSecrets compiles the ruleset once per process.
func loadSecrets() (*secretEngine, error) {
	secretsOnce.Do(func() { secrets, secretsErr = buildSecretEngine() })
	return secrets, secretsErr
}

// SecretRuleCount is the number of secret rules loaded (for the catalog).
func SecretRuleCount() int {
	e, err := loadSecrets()
	if err != nil {
		return 0
	}
	return len(e.rules)
}

func compileAllowlist(a gitleaksAllowlist) (allowlist, error) {
	out := allowlist{and: strings.EqualFold(a.Condition, "AND"), target: a.RegexTarget}
	if out.target == "" {
		out.target = "secret"
	}
	for _, r := range a.Regexes {
		re, err := regexp.Compile(r)
		if err != nil {
			return out, err
		}
		out.regexes = append(out.regexes, re)
	}
	for _, s := range a.Stopwords {
		out.stopwords = append(out.stopwords, strings.ToLower(s))
	}
	return out, nil
}

func buildSecretEngine() (*secretEngine, error) {
	var f gitleaksFile
	if err := toml.Unmarshal(gitleaksTOML, &f); err != nil {
		return nil, fmt.Errorf("guardrail: parse gitleaks rules: %w", err)
	}
	e := &secretEngine{}
	globals := append([]gitleaksAllowlist{f.Allowlist}, f.Allowlists...)
	for _, g := range globals {
		if len(g.Regexes) == 0 && len(g.Stopwords) == 0 {
			continue // path-only allowlists do not apply to request text
		}
		al, err := compileAllowlist(g)
		if err != nil {
			return nil, fmt.Errorf("guardrail: global allowlist: %w", err)
		}
		e.globalAllow = append(e.globalAllow, al)
	}
	all := append(f.Rules, tokamakRules(currentAPIKeyPrefix())...)
	var keywords []string
	kwIndex := map[string]int{}
	for _, gr := range all {
		if gr.Regex == "" {
			continue // path-only rules (file names) do not apply to request text
		}
		re, err := regexp.Compile(gr.Regex)
		if err != nil {
			return nil, fmt.Errorf("guardrail: rule %s: %w", gr.ID, err)
		}
		r := &secretRule{id: gr.ID, re: re, secretGroup: gr.SecretGroup, entropy: gr.Entropy,
			multiline: strings.Contains(gr.Regex, `\s\S`) || strings.Contains(gr.Regex, "(?s"),
			tag:       "[" + strings.ToUpper(strings.ReplaceAll(gr.ID, "-", "_")) + "]"}
		if rest, ok := strings.CutPrefix(gr.Regex, `(?i)[\w.-]{0,50}?`); ok && strings.HasPrefix(rest, "(?:") {
			r.anchored, err = regexp.Compile(`(?i)^` + rest)
		} else if rest, ok := strings.CutPrefix(gr.Regex, `[\w.-]{0,50}?(?i:[\w.-]{0,50}?`); ok {
			r.anchored, err = regexp.Compile(`^(?i:` + rest)
		}
		if err != nil {
			return nil, fmt.Errorf("guardrail: rule %s (anchored): %w", gr.ID, err)
		}
		if r.anchored == nil {
			if ws, ok := startsAtKeyword(gr.Regex, gr.Keywords); ok {
				r.anchored, err = regexp.Compile(`^(?:` + gr.Regex + `)`)
				if err != nil {
					return nil, fmt.Errorf("guardrail: rule %s (anchored): %w", gr.ID, err)
				}
				r.wordStart = ws
			}
		}
		if r.anchored == nil {
			r.required = requiredLiterals(gr.Regex)
		}
		if r.multiline && !strings.Contains(gr.ID, "private-key") {
			r.multiline = false
			r.wideWindow = true
		}
		for _, a := range gr.Allowlists {
			if len(a.Paths) > 0 && len(a.Regexes) == 0 && len(a.Stopwords) == 0 {
				continue
			}
			al, err := compileAllowlist(a)
			if err != nil {
				return nil, fmt.Errorf("guardrail: rule %s allowlist: %w", gr.ID, err)
			}
			r.allow = append(r.allow, al)
		}
		idx := len(e.rules)
		e.rules = append(e.rules, r)
		if len(gr.Keywords) == 0 {
			e.always = append(e.always, idx)
			continue
		}
		for _, kw := range gr.Keywords {
			kw = strings.ToLower(kw)
			k, ok := kwIndex[kw]
			if !ok {
				k = len(keywords)
				kwIndex[kw] = k
				keywords = append(keywords, kw)
				e.kwRules = append(e.kwRules, nil)
			}
			e.kwRules[k] = append(e.kwRules[k], idx)
		}
	}
	e.ac = newAC(keywords)
	e.maxLen = 256
	return e, nil
}

// DefaultAPIKeyPrefix is the API key prefix when none is configured.
const DefaultAPIKeyPrefix = "sk_live"

var apiKeyPrefix atomic.Value // string

// SetAPIKeyPrefix sets the deployment's API key prefix (API_KEY_PREFIX) for
// the tokamak-api-key rule. Call it while wiring, before the first request:
// the secret engine is built once, on first use.
func SetAPIKeyPrefix(prefix string) {
	if prefix = strings.TrimSpace(prefix); prefix != "" {
		apiKeyPrefix.Store(prefix)
	}
}

func currentAPIKeyPrefix() string {
	if p, ok := apiKeyPrefix.Load().(string); ok && p != "" {
		return p
	}
	return DefaultAPIKeyPrefix
}

// tokamakRules are secrets gitleaks does not cover in request text. The
// Tokamak key rule follows the deployment's key prefix (auth mints
// prefix + "_" + hex).
func tokamakRules(keyPrefix string) []gitleaksRule {
	keyword := keyPrefix + "_"
	return append(append([]gitleaksRule(nil), tokamakStaticRules...), gitleaksRule{
		ID:          "tokamak-api-key",
		Description: "Tokamak API key",
		Regex:       `\b(` + regexp.QuoteMeta(keyword) + `[A-Za-z0-9]{24,64})\b`,
		Keywords:    []string{strings.ToLower(keyword)},
	})
}

var tokamakStaticRules = []gitleaksRule{
	{
		ID:          "password-in-url",
		Description: "Credentials embedded in a connection URL",
		Regex:       `(?i)\b[a-z][a-z0-9+.-]{1,20}://[^\s:/@'"]{1,64}:([^\s:/@'"]{3,128})@[a-z0-9.-]+`,
		SecretGroup: 1,
		Keywords:    []string{"://"},
		Allowlists: []gitleaksAllowlist{{Regexes: []string{
			`(?i)^(?:password|passwd|pass|pwd|secret|changeme|xxx+|\*+|<[^>]*>|\$\{?[A-Z_]+\}?)$`,
		}}},
	},
}

const (
	lineWindowCap   = 1024
	multilineWindow = 16 << 10
	windowBefore    = 160
	windowAfter     = 320
	maxMergedWindow = 1024
	anchoredWindow  = 8 << 10
	wideWindow      = 640
)

func isASCIIWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// startsAtKeyword reports whether every match of pattern must begin with a
// literal that itself begins with one of the rule's keywords — then the regex
// only ever needs to run anchored at keyword occurrences. It also reports
// whether the pattern opens with \b.
func startsAtKeyword(pattern string, keywords []string) (wordStart bool, ok bool) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return false, false
	}
	re = re.Simplify()
	lits, ws, ok := firstLiterals(re)
	if !ok || len(lits) == 0 {
		return false, false
	}
	for _, l := range lits {
		l = strings.ToLower(l)
		found := false
		for _, k := range keywords {
			if k = strings.ToLower(k); k != "" && strings.HasPrefix(l, k) {
				found = true
				break
			}
		}
		if !found {
			return false, false
		}
	}
	return ws, true
}

// requiredLiterals returns literals (3+ bytes, lower-cased) that every match of
// pattern contains — a cheap substring prefilter for the regex.
func requiredLiterals(pattern string) []string {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	set := mustContain(re.Simplify())
	var out []string
	for l := range set {
		if len(l) >= 3 {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

func mustContain(re *syntax.Regexp) map[string]bool {
	switch re.Op {
	case syntax.OpLiteral:
		return map[string]bool{strings.ToLower(string(re.Rune)): true}
	case syntax.OpCapture:
		return mustContain(re.Sub[0])
	case syntax.OpPlus:
		return mustContain(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min >= 1 {
			return mustContain(re.Sub[0])
		}
	case syntax.OpConcat:
		out := map[string]bool{}
		for _, sub := range re.Sub {
			for l := range mustContain(sub) {
				out[l] = true
			}
		}
		return out
	case syntax.OpAlternate:
		var common map[string]bool
		for _, sub := range re.Sub {
			got := mustContain(sub)
			if common == nil {
				common = got
				continue
			}
			for l := range common {
				if !got[l] {
					delete(common, l)
				}
			}
		}
		return common
	default:
		// values not listed above need no handling here
	}
	return map[string]bool{}
}

// firstLiterals is the set of literal strings every match starts with.
func firstLiterals(re *syntax.Regexp) ([]string, bool, bool) {
	switch re.Op {
	case syntax.OpLiteral:
		return []string{string(re.Rune)}, false, true
	case syntax.OpCapture:
		return firstLiterals(re.Sub[0])
	case syntax.OpConcat:
		ws := false
		for i, sub := range re.Sub {
			if sub.Op == syntax.OpWordBoundary {
				ws = true
				continue
			}
			if sub.Op == syntax.OpBeginLine || sub.Op == syntax.OpBeginText {
				continue
			}
			lits, ws2, ok := firstLiterals(sub)
			if !ok {
				return nil, false, false
			}
			// a literal followed by more literal text: extend the prefix
			if len(lits) == 1 && i+1 < len(re.Sub) && re.Sub[i+1].Op == syntax.OpLiteral && sub.Op == syntax.OpLiteral {
				lits = []string{lits[0] + string(re.Sub[i+1].Rune)}
			}
			return lits, ws || ws2, true
		}
		return nil, false, false
	case syntax.OpAlternate:
		var out []string
		ws := false
		for _, sub := range re.Sub {
			lits, w, ok := firstLiterals(sub)
			if !ok {
				return nil, false, false
			}
			ws = ws || w
			out = append(out, lits...)
		}
		return out, ws, true
	default:
		// values not listed above need no handling here
	}
	return nil, false, false
}

// detect returns every secret in text. lower is asciiLower(text).
func (e *secretEngine) detect(text, lower string, exclude map[string]bool) []hit {
	byRule := map[int][]int{}
	e.ac.scan(lower, func(kw, end int) {
		for _, r := range e.kwRules[kw] {
			if e.rules[r].anchored != nil {
				end -= e.ac.lens[kw] // anchored rules run from the keyword's start
			}
			byRule[r] = append(byRule[r], end)
			if e.rules[r].anchored != nil {
				end += e.ac.lens[kw]
			}
		}
	})
	var hits []hit
	run := func(idx int, from, to int) {
		r := e.rules[idx]
		if exclude[r.id] {
			return
		}
		window := text[from:to]
		if len(r.required) > 0 {
			lw := lower[from:to]
			for _, lit := range r.required {
				if !strings.Contains(lw, lit) {
					return
				}
			}
		}
		var all [][]int
		if r.anchored != nil {
			if m := r.anchored.FindStringSubmatchIndex(window); m != nil {
				all = [][]int{m}
			}
		} else {
			all = r.re.FindAllStringSubmatchIndex(window, -1)
		}
		for _, m := range all {
			ms, me := m[0], m[1]
			ss, se := ms, me
			switch {
			case r.secretGroup > 0 && 2*r.secretGroup+1 < len(m) && m[2*r.secretGroup] >= 0:
				ss, se = m[2*r.secretGroup], m[2*r.secretGroup+1]
			case r.secretGroup == 0 && len(m) > 2:
				for g := 1; 2*g+1 < len(m); g++ {
					if m[2*g] >= 0 && m[2*g+1] > m[2*g] {
						ss, se = m[2*g], m[2*g+1]
						break
					}
				}
			}
			secret := window[ss:se]
			if r.entropy > 0 && shannon(secret) < r.entropy {
				continue
			}
			line := lineAround(window, ms, me)
			if e.allowed(r, secret, window[ms:me], line) {
				continue
			}
			hits = append(hits, hit{start: from + ss, end: from + se, entity: r.id, score: 0.95, ruleType: RuleSecrets})
		}
	}
	for idx, ends := range byRule {
		if e.rules[idx].anchored != nil {
			last := -1
			for _, st := range ends {
				if st == last || exclude[e.rules[idx].id] {
					continue
				}
				last = st
				if e.rules[idx].wordStart && st > 0 && isASCIIWord(text[st-1]) {
					continue
				}
				run(idx, st, clampUTF8End(text, minInt(len(text), st+anchoredWindow)))
			}
			continue
		}
		sort.Ints(ends)
		multiline := e.rules[idx].multiline
		// Small windows around each keyword keep Go's regexp on its fast
		// bounded backtracker; overlapping windows merge up to a cap and the
		// hits are de-duplicated by absolute span.
		curFrom, curTo := -1, -1
		for _, end := range ends {
			from, to := keywordWindow(text, end, multiline)
			if e.rules[idx].wideWindow {
				from = clampUTF8(text, maxInt(0, end-wideWindow))
				to = clampUTF8End(text, minInt(len(text), end+wideWindow))
			}
			if curTo >= 0 && from <= curTo && (multiline || to-curFrom <= maxMergedWindow) {
				if to > curTo {
					curTo = to
				}
				continue
			}
			if curTo >= 0 {
				run(idx, curFrom, curTo)
			}
			curFrom, curTo = from, to
		}
		if curTo >= 0 {
			run(idx, curFrom, curTo)
		}
	}
	for _, idx := range e.always {
		run(idx, 0, len(text))
	}
	return dedupeHits(hits)
}

func dedupeHits(hits []hit) []hit {
	if len(hits) < 2 {
		return hits
	}
	seen := make(map[[2]int]string, len(hits))
	out := hits[:0]
	for _, h := range hits {
		k := [2]int{h.start, h.end}
		if prev, ok := seen[k]; ok && prev == h.entity {
			continue
		}
		seen[k] = h.entity
		out = append(out, h)
	}
	return out
}

// keywordWindow is the slice of text a rule's regex runs over for one keyword
// occurrence ending at end: a bounded neighbourhood, widened back to a word
// boundary so a \b at the window edge is a real one.
func keywordWindow(text string, end int, multiline bool) (int, int) {
	from := end - windowBefore
	if from < 0 {
		from = 0
	}
	for i := 0; i < 64 && from > 0 && isWordByte(text[from-1]); i++ {
		from--
	}
	after := windowAfter
	if multiline {
		after = multilineWindow
	}
	to := end + after
	if to > len(text) {
		to = len(text)
	}
	for i := 0; i < 64 && to < len(text) && isWordByte(text[to]); i++ {
		to++
	}
	return clampUTF8(text, from), clampUTF8End(text, to)
}

func isWordByte(c byte) bool {
	return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// reMaskTag is a tag this engine itself writes ([AWS_ACCESS_TOKEN], …): an
// answer that repeats a masked prompt must not be re-detected as a secret.
var reMaskTag = regexp.MustCompile(`^\[[A-Z0-9_]{2,64}\]$`)

func (e *secretEngine) allowed(r *secretRule, secret, match, line string) bool {
	if reMaskTag.MatchString(secret) {
		return true
	}
	check := func(a allowlist) bool {
		var results []bool
		if len(a.regexes) > 0 {
			target := secret
			switch a.target {
			case "match":
				target = match
			case "line":
				target = line
			}
			hitRe := false
			for _, re := range a.regexes {
				if re.MatchString(target) {
					hitRe = true
					break
				}
			}
			results = append(results, hitRe)
		}
		if len(a.stopwords) > 0 {
			ls := strings.ToLower(secret)
			hitSW := false
			for _, sw := range a.stopwords {
				if strings.Contains(ls, sw) {
					hitSW = true
					break
				}
			}
			results = append(results, hitSW)
		}
		if len(results) == 0 {
			return false
		}
		if a.and {
			for _, ok := range results {
				if !ok {
					return false
				}
			}
			return true
		}
		for _, ok := range results {
			if ok {
				return true
			}
		}
		return false
	}
	for _, a := range r.allow {
		if check(a) {
			return true
		}
	}
	for _, a := range e.globalAllow {
		if check(a) {
			return true
		}
	}
	return false
}

func lineAround(s string, from, to int) string {
	a := strings.LastIndexByte(s[:from], '\n') + 1
	b := len(s)
	if i := strings.IndexByte(s[to:], '\n'); i >= 0 {
		b = to + i
	}
	return s[a:b]
}

func shannon(s string) float64 {
	if s == "" {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	h := 0.0
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// clampUTF8 moves i back to the start of a UTF-8 sequence.
func clampUTF8(s string, i int) int {
	for i > 0 && i < len(s) && s[i]&0xC0 == 0x80 {
		i--
	}
	return i
}

// clampUTF8End moves i forward to the end of a UTF-8 sequence.
func clampUTF8End(s string, i int) int {
	for i < len(s) && s[i]&0xC0 == 0x80 {
		i++
	}
	return i
}

// asciiLower lowercases ASCII letters only, so byte offsets are preserved.
func asciiLower(s string) string {
	b := []byte(s)
	changed := false
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
			changed = true
		}
	}
	if !changed {
		return s
	}
	return string(b)
}
