package insightsummaryrepo_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/infra/database/migrationtest"
	"tokamak/core/internal/infra/database/repository/insightsummaryrepo"
)

// This suite resets the standard migration-test schema. It must run serially,
// on an explicitly disposable TOKAMAK_TEST_DATABASE_URL, never a restored DB.
func TestDurableSummaryClaimsPostgres(t *testing.T) {
	h := migrationtest.New(t)
	h.MigrateTo(t, 1)
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	first, second := insightsummaryrepo.NewRepository(db), insightsummaryrepo.NewRepository(db)
	h.Exec(t, `INSERT INTO organizations(id,public_id,name,slug,internal_model) VALUES
 (910001,'org_summary_one','Synthetic One','summary-one','synthetic-model'),(910002,'org_summary_two','Synthetic Two','summary-two','')`)
	h.Exec(t, `INSERT INTO users(id,issuer,subject,email,name) VALUES
 (920001,'synthetic','summary-one','summary-one@example.invalid','Synthetic One'),(920002,'synthetic','summary-two','summary-two@example.invalid','Synthetic Two')`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	seed := func(t *testing.T, name string) string {
		t.Helper()
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
		h.Exec(t, `INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,started_at,last_seen_at)
 VALUES ($1,910001,920001,'synthetic',$2,now()-interval '2 hours',now()-interval '1 hour')`, id, name)
		insertSummaryCapture(t, h, id, 1, 910001, 920001)
		return id
	}
	acquire := func(t *testing.T, store insightsummary.Store, id, token string) insightsummary.SessionClaim {
		t.Helper()
		c, err := store.ClaimSession(ctx, insightsummary.ClaimRequest{SessionID: id, Token: token, Lease: insightsummary.SessionClaimLease})
		require.NoError(t, err)
		require.NotNil(t, c)
		return *c
	}
	captureIDs := func(t *testing.T, id string) []int64 {
		t.Helper()
		captures, err := first.Captures(ctx, id)
		require.NoError(t, err)
		ids := make([]int64, len(captures))
		for i, c := range captures {
			ids[i] = c.ID
		}
		return ids
	}

	t.Run("two workers exclude live ownership and release all locks", func(t *testing.T) {
		id := seed(t, "concurrent")
		type result struct {
			claim *insightsummary.SessionClaim
			err   error
		}
		start, results := make(chan struct{}), make(chan result, 2)
		for i, store := range []insightsummary.Store{first, second} {
			go func() {
				<-start
				c, err := store.ClaimSession(ctx, insightsummary.ClaimRequest{SessionID: id, Token: fmt.Sprintf("worker-%d", i), Lease: insightsummary.SessionClaimLease})
				results <- result{c, err}
			}()
		}
		close(start)
		var winner *insightsummary.SessionClaim
		for i := 0; i < 2; i++ {
			r := <-results
			require.NoError(t, r.err)
			if r.claim != nil {
				require.Nil(t, winner)
				winner = r.claim
			}
		}
		require.NotNil(t, winner)
		// A model could block now, but neither the session nor claim stays locked.
		tx, err := h.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SELECT id FROM client_sessions WHERE id=$1 FOR UPDATE NOWAIT`, id)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `SELECT fence FROM insights_summary_claims WHERE session_row_id=$1 FOR UPDATE NOWAIT`, id)
		require.NoError(t, err)
		require.NoError(t, tx.Rollback())
		changed, err := first.ReleaseSessionClaim(ctx, *winner, 0)
		require.NoError(t, err)
		require.True(t, changed)
	})

	t.Run("expired completion renewal and release cannot affect successor", func(t *testing.T) {
		id := seed(t, "expired")
		old := acquire(t, first, id, "expired-worker")
		ids := captureIDs(t, id)
		expireSummaryClaim(t, h, id)
		changed, err := first.RenewSessionClaim(ctx, old, insightsummary.SessionClaimLease)
		require.NoError(t, err)
		require.False(t, changed)
		changed, err = first.ReleaseSessionClaim(ctx, old, 0)
		require.NoError(t, err)
		require.False(t, changed)
		require.ErrorIs(t, first.PutSessionSummary(ctx, old, syntheticSessionSummary(old), ids), insightsummary.ErrClaimLost)
		fresh := acquire(t, second, id, "successor-worker")
		require.Equal(t, old.Fence+1, fresh.Fence)
		require.NotEqual(t, old.Token, fresh.Token)
		for _, stale := range []insightsummary.SessionClaim{old, func() insightsummary.SessionClaim { c := fresh; c.Token = "wrong-token"; return c }()} {
			changed, err = first.RenewSessionClaim(ctx, stale, insightsummary.SessionClaimLease)
			require.NoError(t, err)
			require.False(t, changed)
			changed, err = first.ReleaseSessionClaim(ctx, stale, 0)
			require.NoError(t, err)
			require.False(t, changed)
			require.ErrorIs(t, first.PutSessionSummary(ctx, stale, syntheticSessionSummary(stale), ids), insightsummary.ErrClaimLost)
		}
		require.Equal(t, fresh.Token, h.QueryStr(t, `SELECT owner_token FROM insights_summary_claims WHERE session_row_id=$1`, id))
		require.NoError(t, second.PutSessionSummary(ctx, fresh, syntheticSessionSummary(fresh), ids))
		require.Equal(t, int64(0), h.QueryInt(t, `SELECT count(*) FROM client_prompt_captures WHERE session_row_id=$1`, id))
		insertSummaryCapture(t, h, id, 2, 910001, 920001)
		next := acquire(t, first, id, "next-arrival-worker")
		require.Equal(t, fresh.Fence+1, next.Fence, "completion must not reset/delete the fence")
		require.Equal(t, 1, next.Attempt)
		changed, err = first.ReleaseSessionClaim(ctx, next, 0)
		require.NoError(t, err)
		require.True(t, changed)
	})

	t.Run("new arrivals and foreign captures survive exact consumed deletion", func(t *testing.T) {
		id := seed(t, "captures")
		c := acquire(t, first, id, "capture-worker")
		consumed := captureIDs(t, id)
		insertSummaryCapture(t, h, id, 2, 910001, 920001)
		insertSummaryCapture(t, h, id, 3, 910002, 920001)
		insertSummaryCapture(t, h, id, 4, 910001, 920002)
		require.Len(t, captureIDs(t, id), 2, "capture reads must agree with the session's org/user")
		foreignID := h.QueryInt(t, `SELECT id FROM client_prompt_captures WHERE session_row_id=$1 AND organization_id=910002`, id)
		consumed = append(consumed, foreignID)
		wrong := syntheticSessionSummary(c)
		wrong.OrganizationID = 910002
		require.ErrorIs(t, first.PutSessionSummary(ctx, c, wrong, consumed), insightsummary.ErrInvalidClaim)
		require.NoError(t, first.PutSessionSummary(ctx, c, syntheticSessionSummary(c), consumed))
		require.Equal(t, int64(3), h.QueryInt(t, `SELECT count(*) FROM client_prompt_captures WHERE session_row_id=$1`, id))
		summary, err := first.GetSessionSummary(ctx, c.OrganizationID, id)
		require.NoError(t, err)
		require.NotNil(t, summary)
		require.Equal(t, int64(1), summary.PromptsPending)
		foreign, err := first.GetSessionSummary(ctx, 910002, id)
		require.NoError(t, err)
		require.Nil(t, foreign)
	})

	t.Run("renewal is bounded and retry eligibility is durable", func(t *testing.T) {
		id := seed(t, "retry")
		c := acquire(t, first, id, "retry-first")
		// Shift a live acquisition close to its absolute deadline, without sleeps.
		h.Exec(t, `UPDATE insights_summary_claims SET claimed_at=clock_timestamp()-interval '4 minutes 30 seconds',
 lease_until=clock_timestamp()+interval '10 seconds', claim_deadline=clock_timestamp()+interval '20 seconds' WHERE session_row_id=$1`, id)
		changed, err := first.RenewSessionClaim(ctx, c, insightsummary.SessionClaimLease)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, int64(1), h.QueryInt(t, `SELECT count(*) FROM insights_summary_claims WHERE session_row_id=$1 AND lease_until=claim_deadline`, id))
		changed, err = first.ReleaseSessionClaim(ctx, c, insightsummary.SummaryRetryMin)
		require.NoError(t, err)
		require.True(t, changed)
		deferred, err := second.ClaimSession(ctx, insightsummary.ClaimRequest{SessionID: id, Token: "too-early", Lease: insightsummary.SessionClaimLease})
		require.NoError(t, err)
		require.Nil(t, deferred)
		h.Exec(t, `UPDATE insights_summary_claims SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE session_row_id=$1`, id)
		next := acquire(t, second, id, "retry-second")
		require.Equal(t, c.Fence+1, next.Fence)
		require.Equal(t, c.Attempt+1, next.Attempt)
		changed, err = second.ReleaseSessionClaim(ctx, next, 0)
		require.NoError(t, err)
		require.True(t, changed)
	})

	t.Run("expiry during completion rolls back summary capture deletion and ownership", func(t *testing.T) {
		id := seed(t, "rollback")
		c := acquire(t, first, id, "rollback-worker")
		ids := captureIDs(t, id)
		h.Exec(t, fmt.Sprintf(`CREATE FUNCTION expire_summary_test_claim() RETURNS trigger LANGUAGE plpgsql AS $body$
 BEGIN
 IF NEW.session_row_id='%s' THEN
 UPDATE insights_summary_claims SET claimed_at=clock_timestamp()-interval '2 minutes',
 lease_until=clock_timestamp()-interval '1 second',claim_deadline=clock_timestamp()+interval '1 minute' WHERE session_row_id=NEW.session_row_id;
 END IF;
 RETURN NEW;
 END $body$;
 CREATE TRIGGER expire_summary_test_claim BEFORE INSERT ON client_session_summaries FOR EACH ROW EXECUTE FUNCTION expire_summary_test_claim()`, id))
		defer h.Exec(t, `DROP TRIGGER expire_summary_test_claim ON client_session_summaries; DROP FUNCTION expire_summary_test_claim()`)
		require.ErrorIs(t, first.PutSessionSummary(ctx, c, syntheticSessionSummary(c), ids), insightsummary.ErrClaimLost)
		require.Equal(t, int64(0), h.QueryInt(t, `SELECT count(*) FROM client_session_summaries WHERE session_row_id=$1`, id))
		require.Equal(t, int64(1), h.QueryInt(t, `SELECT count(*) FROM client_prompt_captures WHERE session_row_id=$1`, id))
		require.Equal(t, c.Token, h.QueryStr(t, `SELECT owner_token FROM insights_summary_claims WHERE session_row_id=$1`, id))
		changed, err := first.ReleaseSessionClaim(ctx, c, 0)
		require.NoError(t, err)
		require.True(t, changed, "trigger-induced expiry must itself be rolled back")
	})

	t.Run("unattempted work precedes retries and missing model is excluded", func(t *testing.T) {
		// Isolate eligibility from the previous subtests without removing their data.
		h.Exec(t, `UPDATE insights_summary_claims SET next_attempt_at=clock_timestamp()+interval '1 hour' WHERE owner_token IS NULL`)
		old := seed(t, "old-failure")
		c := acquire(t, first, old, "old-failure-worker")
		changed, err := first.ReleaseSessionClaim(ctx, c, 0)
		require.NoError(t, err)
		require.True(t, changed)
		ready := seed(t, "ready-unattempted")
		missing := seed(t, "missing-model")
		h.Exec(t, `UPDATE client_sessions SET organization_id=910002 WHERE id=$1`, missing)
		h.Exec(t, `UPDATE client_prompt_captures SET organization_id=910002 WHERE session_row_id=$1`, missing)
		claim, err := second.ClaimSession(ctx, insightsummary.ClaimRequest{QuietBefore: time.Now().Add(-insightsummary.QuietBefore),
			Filter: insightsummary.PendingFilter{RequireOrganizationModel: true}, Token: "fair-worker", Lease: insightsummary.SessionClaimLease})
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, ready, claim.SessionID)
		changed, err = second.ReleaseSessionClaim(ctx, *claim, 0)
		require.NoError(t, err)
		require.True(t, changed)
		filtered, err := first.ClaimSession(ctx, insightsummary.ClaimRequest{SessionID: missing, Filter: insightsummary.PendingFilter{RequireOrganizationModel: true}, Token: "missing-worker", Lease: insightsummary.SessionClaimLease})
		require.NoError(t, err)
		require.Nil(t, filtered)
	})
}

func insertSummaryCapture(t *testing.T, h *migrationtest.Harness, session string, number int, org, user uint) {
	t.Helper()
	event := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d", session, number))))
	h.Exec(t, `INSERT INTO client_prompt_captures(event_id,organization_id,user_id,session_row_id,occurred_at,prompt)
 VALUES ($1,$2,$3,$4,now()-interval '1 hour',$5)`, event, org, user, session, "Synthetic capture "+fmt.Sprint(number))
}

func expireSummaryClaim(t *testing.T, h *migrationtest.Harness, session string) {
	t.Helper()
	h.Exec(t, `UPDATE insights_summary_claims SET claimed_at=clock_timestamp()-interval '2 minutes',
 lease_until=clock_timestamp()-interval '1 second',claim_deadline=clock_timestamp()+interval '1 minute' WHERE session_row_id=$1`, session)
}

func syntheticSessionSummary(c insightsummary.SessionClaim) *insightsummary.SessionSummary {
	return &insightsummary.SessionSummary{SessionID: c.SessionID, OrganizationID: c.OrganizationID, UserID: c.UserID,
		Summary: "Synthetic summary", Themes: []string{"testing"}, Requests: []insightsummary.RequestSummary{}, PromptsCovered: 1, Model: "synthetic-model", GeneratedAt: time.Now().UTC()}
}

func TestDurableSummaryClaimValidation(t *testing.T) {
	// Invalid input is rejected before needing a database connection.
	repo := insightsummaryrepo.NewRepository(nil)
	for _, req := range []insightsummary.ClaimRequest{{Token: "", Lease: time.Minute}, {Token: strings.Repeat("x", 101), Lease: time.Minute},
		{Token: "token", Lease: 0}, {Token: "token", Lease: time.Nanosecond}, {Token: "token", Lease: time.Minute + time.Second}} {
		_, err := repo.ClaimSession(context.Background(), req)
		require.ErrorIs(t, err, insightsummary.ErrInvalidClaim)
	}
}
