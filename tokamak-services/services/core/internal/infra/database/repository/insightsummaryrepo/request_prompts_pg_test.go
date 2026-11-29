package insightsummaryrepo_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tokamak/core/internal/domain/requestprompt"
	"tokamak/core/internal/infra/database/migrationtest"
	"tokamak/core/internal/infra/database/repository/insightsummaryrepo"
	"tokamak/core/internal/infra/database/repository/requestpromptrepo"
)

// Staged request prompts wait for their session row, are adopted
// once into the captures the summariser reads, stay as the replay ledger so a
// resent turn is never adopted twice, raise a summarised session's pending
// count, and are swept with the captures. Resets the standard migration-test
// schema: serial, on a disposable TOKAMAK_TEST_DATABASE_URL only.
func TestRequestPromptAdoptionPostgres(t *testing.T) {
	h := migrationtest.New(t)
	h.MigrateTo(t, 1)
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	summaries, staging := insightsummaryrepo.NewRepository(db), requestpromptrepo.NewRepository(db)
	h.Exec(t, `INSERT INTO organizations(id,public_id,name,slug,internal_model) VALUES (930001,'org_request_prompts','Synthetic','request-prompts','synthetic-model')`)
	h.Exec(t, `INSERT INTO users(id,issuer,subject,email,name) VALUES (940001,'synthetic','request-prompts','request-prompts@example.invalid','Synthetic')`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	row := func(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }
	built, notYet := row("built"), row("not-yet")
	h.Exec(t, `INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,source,started_at,last_seen_at)
 VALUES ($1,930001,940001,'deepseek-harness','conv:built','api',now()-interval '2 hours',now()-interval '1 hour')`, built)
	capture := func(rowID string, index int, text string) requestprompt.Capture {
		return requestprompt.Capture{EventID: requestprompt.EventID(rowID, index, text), OrganizationID: 930001, UserID: 940001,
			SessionRowID: rowID, OccurredAt: time.Now().UTC(), Prompt: text}
	}

	require.NoError(t, staging.StagePrompts(ctx, []requestprompt.Capture{capture(built, 0, "Fix ticket A"), capture(built, 2, "and B"), capture(notYet, 0, "later")}))
	require.NoError(t, staging.StagePrompts(ctx, []requestprompt.Capture{capture(built, 0, "Fix ticket A")}), "a replayed turn is not an error")
	require.Equal(t, int64(3), h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures`))

	waiting, err := summaries.PromptsWaiting(ctx, 930001, built)
	require.NoError(t, err)
	require.True(t, waiting, "staged prompts keep the summary pending")
	waiting, err = summaries.PromptsWaiting(ctx, 930001, row("nothing"))
	require.NoError(t, err)
	require.False(t, waiting)

	n, err := summaries.AdoptRequestPrompts(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n, "only prompts whose session row exists are adopted")
	require.Equal(t, int64(2), h.QueryInt(t, `SELECT count(*) FROM client_prompt_captures WHERE session_row_id=$1`, built))
	require.Equal(t, int64(1), h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures WHERE adopted_at IS NULL AND session_row_id=$1`, notYet))
	require.Equal(t, int64(0), h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures WHERE adopted_at IS NOT NULL AND prompt IS NOT NULL`),
		"adoption blanks the staged text; only the capture keeps it")
	n, err = summaries.AdoptRequestPrompts(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "adoption is once")

	// Summarised and consumed, then the agent resends the same turn: the
	// ledger keeps it from being summarised a second time.
	h.Exec(t, `DELETE FROM client_prompt_captures WHERE session_row_id=$1`, built)
	require.NoError(t, staging.StagePrompts(ctx, []requestprompt.Capture{capture(built, 2, "and B")}))
	n, err = summaries.AdoptRequestPrompts(ctx)
	require.NoError(t, err)
	require.Zero(t, n)

	// A new turn on a summarised session raises its pending count.
	h.Exec(t, `INSERT INTO client_session_summaries(session_row_id,organization_id,user_id,summary,prompts_covered) VALUES ($1,930001,940001,'did things',2)`, built)
	require.NoError(t, staging.StagePrompts(ctx, []requestprompt.Capture{capture(built, 4, "now ship it")}))
	n, err = summaries.AdoptRequestPrompts(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, int64(1), h.QueryInt(t, `SELECT prompts_pending FROM client_session_summaries WHERE session_row_id=$1`, built))

	// A session with telemetry may still receive prompts: never no_prompts.
	otel := row("otel")
	h.Exec(t, `INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,source,started_at,last_seen_at)
 VALUES ($1,930001,940001,'claude-code','otel-1','otel',now()-interval '2 hours',now()-interval '1 hour')`, otel)
	waiting, err = summaries.PromptsWaiting(ctx, 930001, otel)
	require.NoError(t, err)
	require.True(t, waiting)

	// Retention drops unadopted text; the text-free ledger outlives it while
	// its session row exists, so a turn resent days later is still refused.
	h.Exec(t, `UPDATE request_prompt_captures SET created_at=now()-interval '4 days'`)
	_, err = summaries.SweepCaptures(ctx, time.Now().Add(-72*time.Hour))
	require.NoError(t, err)
	require.Zero(t, h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures WHERE adopted_at IS NULL`))
	require.Equal(t, int64(3), h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures WHERE session_row_id=$1`, built))
	require.NoError(t, staging.StagePrompts(ctx, []requestprompt.Capture{capture(built, 0, "Fix ticket A")}))
	n, err = summaries.AdoptRequestPrompts(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "the ledger outlives the text retention")

	h.Exec(t, `DELETE FROM client_sessions WHERE id=$1`, built)
	_, err = summaries.SweepCaptures(ctx, time.Now().Add(-72*time.Hour))
	require.NoError(t, err)
	require.Zero(t, h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures`), "the ledger goes with its session row")
}

// A prompt sent while a telemetry session of the same owner and key was open
// belongs to that session (its request window-joins it): it is retired, not
// summarised on the conversation session too. Another key's telemetry, or
// none, leaves it to the conversation.
func TestRequestPromptsCoveredByTelemetryAreRetiredPostgres(t *testing.T) {
	h := migrationtest.New(t)
	h.MigrateTo(t, 1)
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	summaries, staging := insightsummaryrepo.NewRepository(db), requestpromptrepo.NewRepository(db)
	h.Exec(t, `INSERT INTO organizations(id,public_id,name,slug,internal_model) VALUES (930101,'org_request_cover','Synthetic','request-cover','synthetic-model')`)
	h.Exec(t, `INSERT INTO users(id,issuer,subject,email,name) VALUES (940101,'synthetic','request-cover','request-cover@example.invalid','Synthetic')`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	row := func(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }
	session := func(id, key, source, sessionID string) {
		h.Exec(t, `INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,source,api_key_id,started_at,last_seen_at)
 VALUES ($1,930101,940101,'copilot',$2,$3,$4,now()-interval '1 hour',now()-interval '10 minutes')`, id, sessionID, source, key)
	}
	covered, uncovered := row("conv-covered"), row("conv-other-key")
	session(covered, "key-a", "api", "conv:covered")
	session(uncovered, "key-b", "api", "conv:other")
	session(row("telemetry"), "key-a", "otel", "otel-session")
	at := time.Now().Add(-30 * time.Minute).UTC()
	stage := func(rowID, text string) requestprompt.Capture {
		return requestprompt.Capture{EventID: requestprompt.EventID(rowID, 0, text), OrganizationID: 930101, UserID: 940101,
			SessionRowID: rowID, OccurredAt: at, Prompt: text}
	}
	require.NoError(t, staging.StagePrompts(ctx, []requestprompt.Capture{stage(covered, "telemetry has it"), stage(uncovered, "only here")}))

	n, err := summaries.AdoptRequestPrompts(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Zero(t, h.QueryInt(t, `SELECT count(*) FROM client_prompt_captures WHERE session_row_id=$1`, covered))
	require.Equal(t, int64(1), h.QueryInt(t, `SELECT count(*) FROM client_prompt_captures WHERE session_row_id=$1`, uncovered))
	require.Zero(t, h.QueryInt(t, `SELECT count(*) FROM request_prompt_captures WHERE prompt IS NOT NULL`), "a retired prompt keeps no text either")
}
