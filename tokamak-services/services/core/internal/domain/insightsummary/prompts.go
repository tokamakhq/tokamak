package insightsummary

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ── prompt construction ──────────────────────────────────────────────────────

const sessionSystemPrompt = `You summarise a software engineer's coding-assistant session for their engineering manager.
You receive the engineer's prompts in order (each may be truncated), the kinds of tools the assistant used after each, and whether the session produced commits or pull requests.
Write for a reader who was not there and wants to understand the work, not its volume. Cover:
- the goal: what the engineer set out to do, and on which component, bug or feature;
- the nature of the session: e.g. debugging, building a feature, refactoring, code review, investigation, documentation, release or operations work;
- the approach and process: how the work unfolded, how the engineer framed and steered the requests, where the direction changed;
- the outcome, in words: what was resolved, shipped, left open or abandoned.
Do not report numbers or activity counts: no counts of prompts, API calls, tool calls, errors, tokens, lines changed or minutes. Activity volume is shown elsewhere; it is not an insight.
Be concrete and neutral in tone. Never judge the person, never guess at motives, never include secrets, credentials, personal data, file contents or code you were shown — describe, do not quote.
Answer with ONE JSON object and nothing else:
{"summary": "2-4 sentences: the goal, the kind of work, how it was approached and how it ended",
 "themes": ["2-6 short lowercase topic tags naming the subject of the work, e.g. \"cors preflight\", \"release notes\""],
 "requests": [{"i": <prompt index starting at 1>, "summary": "one sentence starting with a verb on what the engineer asked for and why, e.g. \"Asked why …\" / \"Requested a fix for …\"", "outcome": "optional short note on what came of it, in words, without counts"}]}
Every prompt index must appear exactly once in "requests".`

const daySystemPrompt = `You write ONE day of an engineering activity log for a manager, from per-session summaries produced earlier.
Each input line is one coding-assistant session: when, who (and team), repository, themes and its summary. Group sessions that worked on the same thing.
Focus on the substance of the work: the goals people pursued, the kind of work (debugging, feature, refactor, review, investigation, operations), the approach taken and how it ended. Do not report numbers or activity counts (sessions, prompts, API or tool calls, lines, commits); volume is shown elsewhere.
Name people or teams only as the input names them. Be neutral and concrete; never rank or judge people; never include secrets or personal data.
Describe only the sessions given. When they are a small share of the day's sessions, do not write as if they were the whole day.
Answer with ONE JSON object and nothing else:
{"headline": "one sentence, at most 25 words, on the day's main thread of work",
 "bullets": ["2-5 items, each one concrete piece of work: the goal, by whom as the input names them, how it was approached and where it ended up; at most 30 words each"],
 "themes": ["1-4 short lowercase topic tags"]}`

const periodSystemPrompt = `You write the period summary of an engineering activity digest for a manager, from day entries produced earlier.
Each day lists who was most active and a headline with bullets. Find the main threads of work across the days: a thread may run over several days.
For each thread describe the goal, the kind of work, how the approach evolved and where it ended up. Do not report numbers or activity counts (sessions, prompts, API or tool calls, lines, commits); volume is shown elsewhere.
Name people or teams only as the input names them. Be neutral and concrete; never rank or judge people; never include secrets or personal data.
Answer with ONE JSON object and nothing else:
{"headline": "one sentence, at most 30 words, on what this scope worked on in the period",
 "highlights": [{"title": "2-6 word name for one thread of work", "detail": "1-2 sentences: the goal, the approach and what came of it", "who": ["people or teams as the input names them"], "days": ["YYYY-MM-DD dates the thread appears on"]}],
 "themes": ["4-8 short lowercase topic tags"]}
Give 3-6 highlights, most significant first. Use only dates that appear in the input.`

func buildSessionPrompt(f *SessionFacts, captures []Capture, tools []ToolEvent, previous *SessionSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Client: %s. Models: %s. Repository: %s.\n", or(f.Client, "unknown"), or(strings.Join(f.Models, ", "), "unknown"), or(f.Repository, "not reported"))
	// Activity counters are deliberately withheld: the model echoes whatever
	// numbers it is given, and volume is not what a summary is for.
	fmt.Fprintf(&b, "Session ran %s to %s. Outcome signals: %s.\n",
		f.StartedAt.UTC().Format("2006-01-02 15:04"), f.LastSeenAt.UTC().Format("2006-01-02 15:04"), outcomeSignals(f.Commits, f.PullRequests))
	if previous != nil && strings.TrimSpace(previous.Summary) != "" {
		fmt.Fprintf(&b, "Earlier summary of this same session (fold it in, do not repeat it verbatim): %s\n", clip(previous.Summary, 800))
	}
	b.WriteString("\nPrompts, in order:\n")
	budget := MaxSessionPromptChars
	grouped := toolsByPrompt(captures, tools)
	for i, c := range captures {
		text := clip(strings.TrimSpace(c.Prompt), MaxPromptChars)
		if budget-len(text) < 0 {
			text = clip(text, max(0, budget))
		}
		budget -= len(text)
		fmt.Fprintf(&b, "\n[%d] %s\n%s\n", i+1, c.OccurredAt.UTC().Format("15:04"), text)
		if t := grouped[i]; len(t) > 0 {
			b.WriteString("tools used after this prompt: " + toolNames(t) + "\n")
		}
		if budget <= 0 {
			fmt.Fprintf(&b, "\n(%d further prompts omitted for length)\n", len(captures)-i-1)
			break
		}
	}
	return b.String()
}

func buildDayPrompt(req DigestRequest, day *DayLine, sessions []SessionForDigest) string {
	var b strings.Builder
	date := localDate(day.Date)
	fmt.Fprintf(&b, "Scope: %s. Day: %s (%s), in the reader's local calendar (UTC%+d min).\n", req.ScopeKind, day.Date, date.Weekday(), req.TZOffsetMinutes)
	fmt.Fprintf(&b, "%d of the day's %d sessions have a summary, listed below.\n\n", len(sessions), day.Sessions)
	shift := tzShift(req.TZOffsetMinutes)
	for _, s := range sessions {
		fmt.Fprintf(&b, "- %s · %s · %s · %s · themes: %s\n  %s\n",
			s.StartedAt.UTC().Add(shift).Format("15:04"), digestWho(req, s), or(s.Repository, "no repository"), outcomeSignals(s.Commits, s.PullRequests),
			or(strings.Join(s.Themes, ", "), "none"), clip(strings.TrimSpace(s.Summary), 600))
	}
	return b.String()
}

func buildPeriodPrompt(req DigestRequest, d *Digest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Scope: %s. Period: %s to %s (the reader's local calendar, UTC%+d min).\n", req.ScopeKind,
		req.Start.Add(tzShift(req.TZOffsetMinutes)).Format("2006-01-02"), req.End.Add(tzShift(req.TZOffsetMinutes)-time.Second).Format("2006-01-02"),
		req.TZOffsetMinutes)
	// Oldest day first: the model reads the period in the order it happened.
	for i := len(d.ByDay) - 1; i >= 0; i-- {
		l := d.ByDay[i]
		fmt.Fprintf(&b, "\n## %s %s", l.Date, localDate(l.Date).Weekday().String()[:3])
		if req.ScopeKind != ScopeMember {
			if len(l.Teams) > 0 {
				fmt.Fprintf(&b, " · teams: %s", strings.Join(l.Teams, ", "))
			}
			if len(l.TopPeople) > 0 {
				names := make([]string, 0, len(l.TopPeople))
				for _, p := range l.TopPeople {
					names = append(names, personLabel(p.Name, p.Team))
				}
				fmt.Fprintf(&b, " · most active: %s", strings.Join(names, ", "))
			}
		}
		b.WriteString("\n")
		if l.Headline == "" {
			b.WriteString("(no summarised sessions this day)\n")
			continue
		}
		b.WriteString(l.Headline + "\n")
		for _, bullet := range l.Bullets {
			b.WriteString("- " + bullet + "\n")
		}
	}
	return b.String()
}

func digestWho(req DigestRequest, s SessionForDigest) string {
	if req.ScopeKind == ScopeMember {
		return "the member"
	}
	if req.ScopeKind == ScopeOrg {
		return personLabel(or(s.UserName, "unknown"), s.TeamName)
	}
	return or(s.UserName, "unknown")
}

func personLabel(name, team string) string {
	if team == "" {
		return name
	}
	return name + " (" + team + ")"
}

// toolsByPrompt assigns each tool event to the latest prompt at or before it.
func toolsByPrompt(captures []Capture, tools []ToolEvent) map[int]map[string]int64 {
	out := map[int]map[string]int64{}
	if len(captures) == 0 {
		return out
	}
	for _, t := range tools {
		idx := -1
		for i, c := range captures {
			if !t.At.Before(c.OccurredAt) {
				idx = i
			} else {
				break
			}
		}
		if idx < 0 {
			continue
		}
		if out[idx] == nil {
			out[idx] = map[string]int64{}
		}
		out[idx][t.Tool]++
	}
	return out
}

// toolNames lists the tools used, most used first, without counts: the
// kinds of tools hint at the approach; their tallies only invite the model
// to repeat numbers.
func toolNames(t map[string]int64) string {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if t[keys[i]] != t[keys[j]] {
			return t[keys[i]] > t[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return strings.Join(keys, ", ")
}

// outcomeSignals states in words whether a session produced commits or pull
// requests, without the counts.
func outcomeSignals(commits, pullRequests int64) string {
	switch {
	case commits > 0 && pullRequests > 0:
		return "made commits and opened a pull request"
	case pullRequests > 0:
		return "opened a pull request"
	case commits > 0:
		return "made commits"
	default:
		return "no commits or pull requests reported"
	}
}

// ── model output ─────────────────────────────────────────────────────────────

type sessionOutput struct {
	Summary  string   `json:"summary"`
	Themes   []string `json:"themes"`
	Requests []struct {
		I       int    `json:"i"`
		Summary string `json:"summary"`
		Outcome string `json:"outcome"`
	} `json:"requests"`
}

type dayOutput struct {
	Headline string   `json:"headline"`
	Bullets  []string `json:"bullets"`
	Themes   []string `json:"themes"`
}

type periodOutput struct {
	Headline   string `json:"headline"`
	Highlights []struct {
		Title  string   `json:"title"`
		Detail string   `json:"detail"`
		Who    []string `json:"who"`
		Days   []string `json:"days"`
	} `json:"highlights"`
	Themes []string `json:"themes"`
}

// extractJSON tolerates a code fence or prose around the object the model
// was told to return alone.
func extractJSON(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "```"); i >= 0 {
		raw = raw[i+3:]
		raw = strings.TrimPrefix(raw, "json")
		if j := strings.Index(raw, "```"); j >= 0 {
			raw = raw[:j]
		}
	}
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return "", errors.New("no JSON object in model output")
	}
	return raw[start : end+1], nil
}

func parseSessionOutput(raw string) (*sessionOutput, error) {
	body, err := extractJSON(raw)
	if err != nil {
		return nil, err
	}
	var out sessionOutput
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Summary) == "" {
		return nil, errors.New("model returned an empty summary")
	}
	return &out, nil
}

func parseDayOutput(raw string) (*dayOutput, error) {
	body, err := extractJSON(raw)
	if err != nil {
		return nil, err
	}
	var out dayOutput
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Headline) == "" {
		return nil, errors.New("model returned an empty day headline")
	}
	return &out, nil
}

func parsePeriodOutput(raw string) (*periodOutput, error) {
	body, err := extractJSON(raw)
	if err != nil {
		return nil, err
	}
	var out periodOutput
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Headline) == "" {
		return nil, errors.New("model returned an empty digest")
	}
	return &out, nil
}

// mergeRequests builds the request lines for the captures just summarised and
// prepends the lines an earlier generation produced, so a regenerated session
// keeps its history in order. A prompt the model skipped still gets a line —
// a generic one — so the count of lines equals the count of prompts.
func mergeRequests(previous *SessionSummary, captures []Capture, tools []ToolEvent, lines []struct {
	I       int    `json:"i"`
	Summary string `json:"summary"`
	Outcome string `json:"outcome"`
}) []RequestSummary {
	byIndex := map[int]struct{ summary, outcome string }{}
	for _, l := range lines {
		if l.I >= 1 && l.I <= len(captures) {
			byIndex[l.I] = struct{ summary, outcome string }{clip(strings.TrimSpace(l.Summary), 400), clip(strings.TrimSpace(l.Outcome), 200)}
		}
	}
	grouped := toolsByPrompt(captures, tools)
	out := []RequestSummary{}
	if previous != nil {
		out = append(out, previous.Requests...)
	}
	for i, c := range captures {
		line := byIndex[i+1]
		if line.summary == "" {
			line.summary = "A request the summary did not describe."
		}
		out = append(out, RequestSummary{At: c.OccurredAt.UTC(), Summary: line.summary, Tools: grouped[i], Outcome: line.outcome})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func normaliseThemes(in []string, max int) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, t := range in {
		t = strings.ToLower(strings.TrimSpace(t))
		t = clip(t, 40)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= max {
			break
		}
	}
	return out
}

// countThemes turns the digest's theme tags into counts of the sessions that
// carried them (exact tag match on the session themes), keeping the model's
// order. Tags no session carried keep a count of zero rather than vanish:
// the model saw something the tags did not capture.
func countThemes(sessions []SessionForDigest, tags []string) []Theme {
	out := []Theme{}
	for _, tag := range normaliseThemes(tags, 8) {
		var n int64
		for _, s := range sessions {
			for _, t := range s.Themes {
				if strings.EqualFold(t, tag) {
					n++
					break
				}
			}
		}
		out = append(out, Theme{Label: tag, Sessions: n})
	}
	return out
}

// normaliseBullets trims, drops empties and duplicates, and bounds a day's
// bullets to five of at most 400 bytes.
func normaliseBullets(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, b := range in {
		b = clip(strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(b), "-•* ")), 400)
		if b == "" || seen[strings.ToLower(b)] {
			continue
		}
		seen[strings.ToLower(b)] = true
		out = append(out, b)
		if len(out) >= 5 {
			break
		}
	}
	return out
}

// normaliseHighlights bounds the period's highlights to six, drops ones with
// no title, and keeps only days the digest actually has, newest first.
func normaliseHighlights(in []struct {
	Title  string   `json:"title"`
	Detail string   `json:"detail"`
	Who    []string `json:"who"`
	Days   []string `json:"days"`
}, days []DayLine) []Highlight {
	known := map[string]bool{}
	for _, d := range days {
		known[d.Date] = true
	}
	out := []Highlight{}
	for _, h := range in {
		title := clip(strings.TrimSpace(h.Title), 80)
		if title == "" {
			continue
		}
		hl := Highlight{Title: title, Detail: clip(strings.TrimSpace(h.Detail), 600), Who: []string{}, Days: []string{}}
		seen := map[string]bool{}
		for _, w := range h.Who {
			w = clip(strings.TrimSpace(w), 60)
			if w != "" && !seen[w] && len(hl.Who) < 6 {
				seen[w] = true
				hl.Who = append(hl.Who, w)
			}
		}
		for _, day := range h.Days {
			day = strings.TrimSpace(day)
			if known[day] && !seen[day] {
				seen[day] = true
				hl.Days = append(hl.Days, day)
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(hl.Days)))
		out = append(out, hl)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func or(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
