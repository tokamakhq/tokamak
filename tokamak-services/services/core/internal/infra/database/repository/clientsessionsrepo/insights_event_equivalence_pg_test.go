package clientsessionsrepo

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

// One migrated schema, isolated rollback-only subtests, and no parallelism: this
// is a correctness fixture, not a benchmark. Expected results are independent of
// the SQL under test, so a baseline and a candidate cannot agree on a regression.
func TestInsightsEventEquivalencePostgres(t *testing.T) {
	db := sessionsTestDB(t)
	t.Run("session filters do not become event filters", func(t *testing.T) {
		f := newInsightsEventFixture(t, db)
		f.session("selected", 910001, 920001, "shared", "codex-cli", 0, 60)
		f.exec(`UPDATE client_sessions SET team_id = 7, api_key_id = 'old-key', models = ARRAY['selected-model']`)
		// Each decoy differs in exactly one session dimension. Dropping any
		// individual scope predicate therefore changes the explicit result.
		for i, change := range []string{
			`team_id = 8`, `api_key_id = 'other-key'`,
			`models = ARRAY['other-model']`, `client_name = 'other-client'`,
		} {
			id := fmt.Sprintf("decoy-%d", i)
			f.session(id, 910001, 920001, id, "codex-cli", 0, 60)
			f.exec(`UPDATE client_sessions SET team_id = 7, api_key_id = 'old-key', models = ARRAY['selected-model'] WHERE session_id = ?`, id)
			f.exec(`UPDATE client_sessions SET `+change+` WHERE session_id = ?`, id)
			f.event(insightsEventRow{session: id, model: "excluded"})
		}
		// Both rotated and unattributed credentials, another client label and
		// another model still belong to the selected session's event history.
		f.event(insightsEventRow{model: "selected-model", client: "unknown"})
		f.event(insightsEventRow{model: "other-model", client: "codex-cli", key: "rotated-key", team: 8})
		f.event(insightsEventRow{model: "other-model"})
		f.event(insightsEventRow{kind: "tool_result", attrs: `{"tool_name":"Read"}`, key: "rotated-key", team: 8})
		f.event(insightsEventRow{kind: "api_error"})
		org, team := uint(910001), uint(7)
		scope := tokenusage.AnalyticsScope{OrganizationID: &org, UserID: "920001", TeamID: &team, APIKeyID: "old-key", Model: "selected-model", Client: "codex-cli"}
		want := clientsessions.Insights{
			ByModel:     []clientsessions.KeyCount{{Key: "other-model", Count: 2}, {Key: "selected-model", Count: 1}},
			ByTool:      []clientsessions.KeyCount{{Key: "Read", Count: 1}},
			Reliability: clientsessions.Reliability{APIErrors: 1},
		}
		f.check(scope, 20, 40, want)
		// TeamIDs replaces TeamID, rather than intersecting with it.
		wrongTeam := uint(99)
		scope.TeamID, scope.TeamIDs = &wrongTeam, []uint{7, 9}
		f.check(scope, 20, 40, want)
		scope.TeamIDs = []uint{99}
		f.check(scope, 20, 40, clientsessions.Insights{})
	})

	t.Run("identity and inclusive session bounds not report bounds", func(t *testing.T) {
		f := newInsightsEventFixture(t, db)
		f.session("selected", 910001, 920001, "shared", "codex-cli", 0, 60)
		for _, minute := range []int{0, 30, 40, 60} {
			f.event(insightsEventRow{minute: minute, model: "inside-session"})
		}
		f.event(insightsEventRow{minute: 0, offset: -time.Microsecond, model: "outside-session"})
		f.event(insightsEventRow{minute: 60, offset: time.Microsecond, model: "outside-session"})
		// Same client and session label, but another user or organization.
		f.session("other-user", 910001, 920002, "shared", "codex-cli", 0, 60)
		f.session("other-org", 910002, 920001, "shared", "codex-cli", 0, 60)
		f.event(insightsEventRow{user: 920002, minute: 35, model: "other-user"})
		f.event(insightsEventRow{org: 910002, minute: 35, model: "other-org"})
		// Session overlap is last_seen >= report start, started < report end.
		f.session("ends-at-start", 910001, 920001, "ends-at-start", "codex-cli", 20, 30)
		f.event(insightsEventRow{session: "ends-at-start", minute: 30, model: "touches-start"})
		f.session("starts-at-end", 910001, 920001, "starts-at-end", "codex-cli", 40, 50)
		f.event(insightsEventRow{session: "starts-at-end", minute: 40, model: "excluded"})
		f.session("before-window", 910001, 920001, "before-window", "codex-cli", 0, 29)
		f.event(insightsEventRow{session: "before-window", minute: 29, model: "excluded"})
		org := uint(910001)
		scope := tokenusage.AnalyticsScope{OrganizationID: &org, UserID: "920001"}
		f.check(scope, 30, 40, clientsessions.Insights{ByModel: []clientsessions.KeyCount{
			{Key: "inside-session", Count: 4}, {Key: "touches-start", Count: 1},
		}})
		f.check(scope, 100, 110, clientsessions.Insights{})
	})

	t.Run("canonical and legacy kinds and JSON tool keys", func(t *testing.T) {
		f := newInsightsEventFixture(t, db)
		f.session("selected", 910001, 920001, "shared", "codex-cli", 0, 60)
		f.event(insightsEventRow{kind: "api_request", name: "client.api_error", model: "canonical", signal: "traces"})
		f.event(insightsEventRow{kind: "unknown", name: "old.client.api_request", model: "legacy"})
		for _, row := range []insightsEventRow{
			{kind: "unknown", name: "api_request", model: "excluded"},
			{kind: "unknown", name: "old.api_request.extra", model: "excluded"},
			{kind: "user_prompt", name: "client.api_request", model: "excluded"},
			{kind: "api_request", model: "excluded", signal: "metrics"},
			{kind: "api_request", model: ""},
			{kind: "user_prompt", name: "client.api_error"},
		} {
			f.event(row)
		}
		for _, kind := range []string{"api_error", "api_retries_exhausted", "api_refusal", "compaction", "subagent_completed", "skill_activated"} {
			f.event(insightsEventRow{kind: kind, name: "unrelated.name"})
			f.event(insightsEventRow{kind: "unknown", name: "old.client." + kind, signal: "traces"})
		}
		for _, attrs := range []string{
			`{"tool_name":"Read"}`, `{"tool_name":"Read"}`, `{"tool_name":"Read"}`,
			`{"tool_name":null}`, `{"tool_name":null}`, `{"tool_name":""}`, `{}`, `null`,
		} {
			f.event(insightsEventRow{kind: "tool_result", attrs: attrs})
		}
		f.event(insightsEventRow{kind: "unknown", name: "old.tool_result", attrs: `{"tool_name":"legacy-tool"}`})
		org := uint(910001)
		// JSON null and an empty string are separate SQL groups, but Scan
		// exposes both as an empty Go string. Preserve both rows and counts.
		f.check(tokenusage.AnalyticsScope{OrganizationID: &org}, 0, 60, clientsessions.Insights{
			ByModel:     []clientsessions.KeyCount{{Key: "canonical", Count: 1}, {Key: "legacy", Count: 1}},
			ByTool:      []clientsessions.KeyCount{{Key: "Read", Count: 3}, {Key: "", Count: 2}, {Key: "", Count: 1}, {Key: "legacy-tool", Count: 1}},
			Reliability: clientsessions.Reliability{APIErrors: 2, RetriesExhausted: 2, Refusals: 2, Compactions: 2, SubagentsCompleted: 2, SkillActivations: 2},
		})
	})

	t.Run("top twelve independently ranked by count then key", func(t *testing.T) {
		f := newInsightsEventFixture(t, db)
		f.session("selected", 910001, 920001, "shared", "codex-cli", 0, 60)
		for i := 14; i >= 1; i-- { // Reverse insertion order must not break ties.
			key := fmt.Sprintf("item-%02d", i)
			f.event(insightsEventRow{model: key})
			f.event(insightsEventRow{kind: "tool_result", attrs: fmt.Sprintf(`{"tool_name":%q}`, key)})
		}
		for i := 0; i < 2; i++ {
			f.event(insightsEventRow{model: "item-14"})
			f.event(insightsEventRow{kind: "tool_result", attrs: `{"tool_name":"item-14"}`})
		}
		f.event(insightsEventRow{kind: "api_error"})
		want := []clientsessions.KeyCount{
			{Key: "item-14", Count: 3}, {Key: "item-01", Count: 1}, {Key: "item-02", Count: 1},
			{Key: "item-03", Count: 1}, {Key: "item-04", Count: 1}, {Key: "item-05", Count: 1},
			{Key: "item-06", Count: 1}, {Key: "item-07", Count: 1}, {Key: "item-08", Count: 1},
			{Key: "item-09", Count: 1}, {Key: "item-10", Count: 1}, {Key: "item-11", Count: 1},
		}
		org := uint(910001)
		f.check(tokenusage.AnalyticsScope{OrganizationID: &org}, 0, 60, clientsessions.Insights{
			ByModel: want, ByTool: want, Reliability: clientsessions.Reliability{APIErrors: 1},
		})
	})

	t.Run("platform opt in and service account exclusion", func(t *testing.T) {
		f := newInsightsEventFixture(t, db)
		for _, row := range []struct {
			org, user uint
			model     string
		}{
			{910001, 920001, "opted-in"}, {910002, 920001, "opted-out"},
			{910003, 920001, "missing-flag"}, {910001, 920003, "agent"},
		} {
			f.session(row.model, row.org, row.user, "shared", "codex-cli", 0, 60)
			f.event(insightsEventRow{org: row.org, user: row.user, model: row.model})
		}
		f.check(tokenusage.AnalyticsScope{}, 0, 60, clientsessions.Insights{
			ByModel: []clientsessions.KeyCount{{Key: "opted-in", Count: 1}},
		})
		// A pinned org's feature admission belongs to the handler, not this
		// repository predicate; agent exclusion still applies to pinned scopes.
		org := uint(910002)
		f.check(tokenusage.AnalyticsScope{OrganizationID: &org}, 0, 60, clientsessions.Insights{
			ByModel: []clientsessions.KeyCount{{Key: "opted-out", Count: 1}},
		})
		org = 910001
		f.check(tokenusage.AnalyticsScope{OrganizationID: &org, UserID: "920003"}, 0, 60, clientsessions.Insights{})
		f.exec(`UPDATE organizations SET enabled_features = '{"insights":false}'::jsonb WHERE id = 910001`)
		f.check(tokenusage.AnalyticsScope{}, 0, 60, clientsessions.Insights{})
	})

	t.Run("join multiplicity is not a semijoin", func(t *testing.T) {
		f := newInsightsEventFixture(t, db)
		// Ingest normally derives one stable ID, but the schema only enforces
		// uniqueness on id, not (organization_id, user_id, session_id). Do not
		// silently turn the existing JOIN into EXISTS or DISTINCT in a rewrite.
		f.session("first", 910001, 920001, "shared", "codex-cli", 0, 60)
		f.session("second", 910001, 920001, "shared", "other-client", 30, 90)
		for _, minute := range []int{15, 45, 75} {
			f.event(insightsEventRow{minute: minute, model: "joined"})
		}
		f.event(insightsEventRow{minute: 45, kind: "tool_result", attrs: `{"tool_name":"Read"}`})
		f.event(insightsEventRow{minute: 45, kind: "api_error"})
		org := uint(910001)
		scope := tokenusage.AnalyticsScope{OrganizationID: &org}
		f.check(scope, 40, 50, clientsessions.Insights{
			ByModel:     []clientsessions.KeyCount{{Key: "joined", Count: 4}},
			ByTool:      []clientsessions.KeyCount{{Key: "Read", Count: 2}},
			Reliability: clientsessions.Reliability{APIErrors: 2},
		})
		scope.Client = "codex-cli"
		f.check(scope, 40, 50, clientsessions.Insights{
			ByModel:     []clientsessions.KeyCount{{Key: "joined", Count: 2}},
			ByTool:      []clientsessions.KeyCount{{Key: "Read", Count: 1}},
			Reliability: clientsessions.Reliability{APIErrors: 1},
		})
	})
}

type insightsEventFixture struct {
	t       *testing.T
	db      *gorm.DB
	start   time.Time
	nextID  int
	capture *benchmarkSQL
}

func newInsightsEventFixture(t *testing.T, db *gorm.DB) *insightsEventFixture {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() {
		if err := tx.Rollback().Error; err != nil {
			t.Errorf("rollback event fixture: %v", err)
		}
	})
	f := &insightsEventFixture{t: t, db: tx, start: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), capture: captureBenchmarkSQL(t, tx)}
	f.exec(`INSERT INTO organizations(id, public_id, name, slug, enabled_features) VALUES
		(910001, 'event_on', 'On', 'event-on', '{"insights":true}'),
		(910002, 'event_off', 'Off', 'event-off', '{"insights":false}'),
		(910003, 'event_missing', 'Missing', 'event-missing', '{}')`)
	f.exec(`INSERT INTO users(id, issuer, subject, email, name, auth_provider) VALUES
		(920001, 'test', 'event-a', 'event-a@example.invalid', 'A', 'jwt'),
		(920002, 'test', 'event-b', 'event-b@example.invalid', 'B', 'jwt'),
		(920003, 'test', 'event-agent', 'event-agent@example.invalid', 'Agent', 'service_account')`)
	return f
}

func (f *insightsEventFixture) exec(sql string, args ...interface{}) {
	f.t.Helper()
	if err := f.db.Exec(sql, args...).Error; err != nil {
		f.t.Fatal(err)
	}
}

func (f *insightsEventFixture) session(id string, org, user uint, session, client string, start, end int) {
	f.t.Helper()
	f.exec(`INSERT INTO client_sessions (id, organization_id, user_id, session_id, client_name, started_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, fmt.Sprintf("%064s", id), org, user, session, client,
		f.start.Add(time.Duration(start)*time.Minute), f.start.Add(time.Duration(end)*time.Minute))
}

type insightsEventRow struct {
	org, user                          uint
	session, kind, name, signal, model string
	attrs, key, client                 string
	team, minute                       int
	offset                             time.Duration
}

// Defaults intentionally differ from the selected session's client/key/team.
// Empty model is preserved so exclusion of model-less API requests is testable.
func (f *insightsEventFixture) event(e insightsEventRow) {
	f.t.Helper()
	if e.org == 0 {
		e.org = 910001
	}
	if e.user == 0 {
		e.user = 920001
	}
	if e.session == "" {
		e.session = "shared"
	}
	if e.kind == "" {
		e.kind = "api_request"
	}
	if e.name == "" {
		e.name = "client." + e.kind
	}
	if e.signal == "" {
		e.signal = "logs"
	}
	if e.attrs == "" {
		e.attrs = `{}`
	}
	if e.client == "" {
		e.client = "mixed-client"
	}
	f.nextID++
	f.exec(`INSERT INTO client_telemetry_events
		(id, organization_id, user_id, session_id, client_name, api_key_id, team_id, signal, kind, name, operation, model, occurred_at, attrs)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, 0), ?, ?, ?, 'chat', ?, ?, ?::jsonb)`,
		fmt.Sprintf("%064d", f.nextID), e.org, e.user, e.session, e.client, e.key, e.team, e.signal, e.kind, e.name, e.model,
		f.start.Add(time.Duration(e.minute)*time.Minute).Add(e.offset), e.attrs)
}

func (f *insightsEventFixture) check(scope tokenusage.AnalyticsScope, start, end int, want clientsessions.Insights) {
	f.t.Helper()
	where, args := scopeSQL(scope, "s")
	args = append([]interface{}{f.start.Add(time.Duration(start) * time.Minute), f.start.Add(time.Duration(end) * time.Minute)}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	f.capture.statements, f.capture.recording = nil, true
	var got clientsessions.Insights
	if err := (&Repository{db: f.db}).insightsEvents(ctx, where, args, &got); err != nil {
		f.t.Fatal(err)
	}
	f.capture.recording = false
	if !reflect.DeepEqual(got, want) {
		f.t.Errorf("event aggregates for scope %+v: got %+v; want %+v", scope, got, want)
	}
	if len(f.capture.statements) != 1 {
		f.t.Fatal("expected one event query")
	}
	// The production path plans the same statement per request inside a
	// read-only transaction; it must return exactly the same aggregates.
	var planned clientsessions.Insights
	if err := (&Repository{db: f.db}).insightsEventsCustomPlan(ctx, where, args, &planned); err != nil {
		f.t.Fatal(err)
	}
	if !reflect.DeepEqual(planned, want) {
		f.t.Errorf("custom-plan aggregates for scope %+v: got %+v; want %+v", scope, planned, want)
	}
}
