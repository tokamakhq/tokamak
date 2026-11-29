package clientsessions

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"tokamak/core/internal/domain/clienttelemetry"
)

// Delta is what one ingest batch adds to one session row. Counters are
// additive; StartedAt takes the minimum and LastSeenAt the maximum on upsert;
// the string attributes fill a blank column and never overwrite a set one.
type Delta struct {
	ID         string
	Scope      clienttelemetry.Scope
	Client     string
	SessionID  string
	StartedAt  time.Time
	LastSeenAt time.Time
	// LaunchID is the `tokamak launch` process id the events carried, when
	// they did; the reconciler joins requests carrying the same id to this
	// row (launch tier).
	LaunchID string

	StartType    string
	TerminalType string
	Entrypoint   string
	AppVersion   string
	Repository   string
	Models       []string

	Prompts       int64
	APIRequests   int64
	APIErrors     int64
	ToolResults   int64
	ToolDecisions int64

	LinesAdded                  int64
	LinesRemoved                int64
	Commits                     int64
	PullRequests                int64
	ReportedInputTokens         int64
	ReportedOutputTokens        int64
	ReportedCacheReadTokens     int64
	ReportedCacheCreationTokens int64
	ReportedCostUSD             float64
	ActiveSeconds               float64
	Events                      int64
}

// RowID is the projection's primary key: the session identity inside the
// authenticated tenant and owner. Two credentials of one owner exporting the
// same session (a key rotation mid-run) fold into one row; two owners with a
// colliding client id never do.
func RowID(organizationID, userID uint, sessionID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%d|%s", organizationID, userID, sessionID)))
	return hex.EncodeToString(sum[:])
}

// Fold aggregates ACCEPTED events (those the event insert actually stored —
// replays and duplicates must be excluded by the caller) into per-session
// deltas. Events without a session id contribute nothing. Only
// delta-temporality sums feed the reported counters: a cumulative export
// re-states a running total on every flush and would be double counted.
//
// Everything is counted by the event's canonical Kind (the adapter
// registry's vocabulary), never by a client's own names: a Codex
// codex.user_prompt, a Cowork cowork.user_prompt and an OMP run.completed
// are all one prompt. Events written before Kind existed are classified
// from their name on the way through.
func Fold(scope clienttelemetry.Scope, events []clienttelemetry.Event) []Delta {
	if scope.OrganizationID == nil || scope.UserID == 0 {
		return nil
	}
	byID := map[string]*Delta{}
	for i := range events {
		e := &events[i]
		if e.SessionID == "" {
			continue
		}
		id := RowID(*scope.OrganizationID, scope.UserID, e.SessionID)
		d := byID[id]
		if d == nil {
			d = &Delta{ID: id, Scope: scope, Client: e.Client, SessionID: e.SessionID, StartedAt: e.OccurredAt, LastSeenAt: e.OccurredAt}
			byID[id] = d
		}
		if d.Client == "unknown" && e.Client != "unknown" {
			d.Client = e.Client
		}
		if e.OccurredAt.Before(d.StartedAt) {
			d.StartedAt = e.OccurredAt
		}
		if e.OccurredAt.After(d.LastSeenAt) {
			d.LastSeenAt = e.OccurredAt
		}
		d.Events++
		fill(&d.LaunchID, e.LaunchID)
		fill(&d.StartType, e.Attrs["start_type"])
		fill(&d.TerminalType, e.Attrs["terminal_type"])
		fill(&d.Entrypoint, e.Attrs["entrypoint"])
		fill(&d.AppVersion, e.Attrs["app_version"])
		fill(&d.Repository, e.Attrs["repository"])
		if e.Model != "" && !contains(d.Models, e.Model) {
			d.Models = append(d.Models, e.Model)
		}
		kind := e.Kind
		if kind == "" {
			kind = clienttelemetry.KindOf(e.Client, e.Name)
		}
		switch e.Signal {
		case "logs", "traces":
			foldEvent(d, kind)
			foldTokens(d, e.Tokens)
		case "metrics":
			foldMetric(d, e, kind)
		}
	}
	out := make([]Delta, 0, len(byID))
	for _, d := range byID {
		sort.Strings(d.Models)
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// foldEvent counts one occurrence of an event kind. A span classified as an
// inference call or a tool run (OpenCode exports traces only) counts like the
// log event another client would have written.
func foldEvent(d *Delta, kind clienttelemetry.Kind) {
	switch kind {
	case clienttelemetry.KindUserPrompt:
		d.Prompts++
	case clienttelemetry.KindAPIRequest:
		d.APIRequests++
	case clienttelemetry.KindAPIError:
		d.APIErrors++
	case clienttelemetry.KindToolResult:
		d.ToolResults++
	case clienttelemetry.KindToolDecision:
		d.ToolDecisions++
	default:
		// values not listed above need no handling here
	}
}

// foldMetric adds a delta-temporality numeric point to the counter its kind
// names; the class attribute is read through CanonicalType so a row written
// with a client spelling (cacheRead) folds like a canonical one.
func foldMetric(d *Delta, e *clienttelemetry.Event, kind clienttelemetry.Kind) {
	if e.Numeric == nil || !e.Delta || *e.Numeric < 0 {
		return
	}
	v := *e.Numeric
	n := int64(v + 0.5)
	class := clienttelemetry.CanonicalType(e.Attrs["type"])
	switch kind {
	case clienttelemetry.KindLinesOfCode:
		switch class {
		case clienttelemetry.TypeAdded:
			d.LinesAdded += n
		case clienttelemetry.TypeRemoved:
			d.LinesRemoved += n
		}
	case clienttelemetry.KindCommit:
		d.Commits += n
	case clienttelemetry.KindPullRequest:
		d.PullRequests += n
	case clienttelemetry.KindTokenUsage:
		switch class {
		case clienttelemetry.TypeInput:
			d.ReportedInputTokens += n
		case clienttelemetry.TypeOutput:
			d.ReportedOutputTokens += n
		case clienttelemetry.TypeCacheRead:
			d.ReportedCacheReadTokens += n
		case clienttelemetry.TypeCacheCreation:
			d.ReportedCacheCreationTokens += n
		}
	case clienttelemetry.KindCost:
		d.ReportedCostUSD += v
	case clienttelemetry.KindActiveTime:
		d.ActiveSeconds += v
	default:
		// values not listed above need no handling here
	}
}

// foldTokens adds a log record's per-response token breakdown (Codex's
// response.completed) to the session that record belongs to. The classes are
// already disjoint: the adapter removed cache reads from the input count.
func foldTokens(d *Delta, tokens map[string]int64) {
	for class, n := range tokens {
		if n <= 0 {
			continue
		}
		switch class {
		case clienttelemetry.TypeInput:
			d.ReportedInputTokens += n
		case clienttelemetry.TypeOutput:
			d.ReportedOutputTokens += n
		case clienttelemetry.TypeCacheRead:
			d.ReportedCacheReadTokens += n
		case clienttelemetry.TypeCacheCreation:
			d.ReportedCacheCreationTokens += n
		}
	}
}

func fill(dst *string, v string) {
	if *dst == "" && v != "" {
		*dst = v
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
