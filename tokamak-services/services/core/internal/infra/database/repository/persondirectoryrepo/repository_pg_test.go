// repository_pg_test.go — the SQL in this package against a real Postgres.
//
// The queries here are the kind that compile and typecheck perfectly and then
// fail at runtime: a varchar user_id cast, a partitioned fact table, named
// parameters, FILTER clauses and a recursive-free CTE chain. None of that is
// exercised by a fake, so these tests run against a live database when one is
// offered and skip otherwise.
//
// Run against the local stack's mirror:
//
//	PERSONDIRECTORY_TEST_DSN='postgres://tokamak:jan_password@localhost:5433/tokamak?sslmode=disable&search_path=tokamak_core' \
//	  go test ./internal/infra/database/repository/persondirectoryrepo/ -run TestPG -v
//
// They are READ-ONLY apart from the login-event test, which writes rows for a
// synthetic user id far outside the real range and deletes them again.
package persondirectoryrepo

import (
	"context"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tokamak/core/internal/domain/persondirectory"
)

// syntheticUser is well above any real id in a restored database, so the
// write test cannot collide with a person's actual history.
const syntheticUser = uint(2_000_000_001)

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("PERSONDIRECTORY_TEST_DSN")
	if dsn == "" {
		t.Skip("PERSONDIRECTORY_TEST_DSN not set; skipping the Postgres-backed directory tests")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Error),
	})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	return db
}

func testWindow() persondirectory.Window {
	end := time.Now().UTC()
	return persondirectory.Window{Start: end.AddDate(0, 0, -30), End: end}
}

func TestPGStats(t *testing.T) {
	repo := New(openTestDB(t))

	stats, err := repo.Stats(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Total <= 0 {
		t.Fatalf("expected a populated database, got total=%d", stats.Total)
	}
	// Each bucket is a subset of the whole, so none can exceed it. This is the
	// check that catches a join fanning out — a LEFT JOIN onto a non-unique
	// CTE would inflate a FILTER count past the row count.
	for name, value := range map[string]int64{
		"active_today":    stats.ActiveToday,
		"idle_14d":        stats.Idle14d,
		"never_requested": stats.NeverRequested,
		"never_logged_in": stats.NeverLoggedIn,
		"errors_24h":      stats.WithErrors24h,
	} {
		if value < 0 || value > stats.Total {
			t.Fatalf("%s = %d is outside 0..%d", name, value, stats.Total)
		}
	}
	t.Logf("total=%d active_today=%d idle14=%d never_requested=%d never_logged_in=%d errors24h=%d",
		stats.Total, stats.ActiveToday, stats.Idle14d, stats.NeverRequested,
		stats.NeverLoggedIn, stats.WithErrors24h)
}

func TestPGListAndFilters(t *testing.T) {
	repo := New(openTestDB(t))
	ctx := context.Background()
	w := testWindow()

	base, err := repo.List(ctx, persondirectory.ListQuery{Limit: 5, Window: w, Sort: persondirectory.SortLastActive})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if base.Total <= 0 || len(base.People) == 0 {
		t.Fatalf("expected people, got total=%d len=%d", base.Total, len(base.People))
	}

	// Newest-first by last activity, with people never seen sorted last.
	var previous *time.Time
	for _, p := range base.People {
		at := p.LastActivity.At
		if previous != nil && at != nil && at.After(*previous) {
			t.Fatalf("last-active sort is not descending: %v after %v", at, previous)
		}
		if at != nil {
			previous = at
		}
	}

	for _, filter := range []string{
		persondirectory.FilterActiveToday,
		persondirectory.FilterIdle14d,
		persondirectory.FilterNeverLoggedIn,
		persondirectory.FilterNeverRequested,
		persondirectory.FilterErrors24h,
	} {
		res, ferr := repo.List(ctx, persondirectory.ListQuery{
			Limit: 3, Window: w, Activity: filter,
		})
		if ferr != nil {
			t.Fatalf("List(%s): %v", filter, ferr)
		}
		if res.Total > base.Total {
			t.Fatalf("filter %s widened the result: %d > %d", filter, res.Total, base.Total)
		}
		t.Logf("filter %-16s -> %d", filter, res.Total)
	}

	// Every sort must at least execute; an invalid ORDER BY is a runtime error.
	for _, sort := range []string{
		persondirectory.SortCreated,
		persondirectory.SortRequests,
		persondirectory.SortName,
	} {
		if _, serr := repo.List(ctx, persondirectory.ListQuery{Limit: 2, Window: w, Sort: sort}); serr != nil {
			t.Fatalf("List(sort=%s): %v", sort, serr)
		}
	}

	// The individuals filter must narrow, never widen.
	personal, err := repo.List(ctx, persondirectory.ListQuery{Limit: 3, Window: w, PersonalOnly: true})
	if err != nil {
		t.Fatalf("List(personal_only): %v", err)
	}
	if personal.Total > base.Total {
		t.Fatalf("personal_only widened the result: %d > %d", personal.Total, base.Total)
	}

	// Search narrows too, and matches case-insensitively.
	if base.People[0].Email != "" {
		found, serr := repo.List(ctx, persondirectory.ListQuery{
			Limit: 5, Window: w, Search: base.People[0].Email,
		})
		if serr != nil {
			t.Fatalf("List(search): %v", serr)
		}
		if found.Total == 0 {
			t.Fatalf("searching for a known address %q found nobody", base.People[0].Email)
		}
	}
}

func TestPGFindAndEnrichment(t *testing.T) {
	repo := New(openTestDB(t))
	ctx := context.Background()
	w := testWindow()

	page, err := repo.List(ctx, persondirectory.ListQuery{Limit: 10, Window: w, Sort: persondirectory.SortRequests})
	if err != nil || len(page.People) == 0 {
		t.Fatalf("List: %v", err)
	}
	// Sorted by requests, so the first row is the busiest person in the
	// window — the one whose enrichment actually has something in it.
	target := page.People[0].ID

	person, err := repo.Find(ctx, target)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if person == nil || person.ID != target {
		t.Fatalf("Find returned %+v for id %d", person, target)
	}

	ids := []uint{target}

	usage, err := repo.UsageStats(ctx, ids, w)
	if err != nil {
		t.Fatalf("UsageStats: %v", err)
	}
	errStats, err := repo.ErrorStats(ctx, ids, time.Now().UTC().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("ErrorStats: %v", err)
	}
	if e, ok := errStats[target]; ok && e.Failed > e.Total {
		t.Fatalf("more failures than requests: %d of %d", e.Failed, e.Total)
	}

	spark, err := repo.Sparklines(ctx, ids, 7)
	if err != nil {
		t.Fatalf("Sparklines: %v", err)
	}
	if got := len(spark[target]); got != 7 {
		t.Fatalf("the sparkline must be dense: expected 7 points, got %d", got)
	}

	daily, err := repo.Daily(ctx, target, w)
	if err != nil {
		t.Fatalf("Daily: %v", err)
	}
	var dailyRequests int64
	for _, d := range daily {
		dailyRequests += d.Requests
	}
	// Both read the same rollup over the same window, so they must agree.
	if u, ok := usage[target]; ok && dailyRequests != u.Requests {
		t.Fatalf("daily series (%d) disagrees with the window total (%d)", dailyRequests, u.Requests)
	}

	if _, err := repo.Breakdown(ctx, target, w); err != nil {
		t.Fatalf("Breakdown: %v", err)
	}
	if _, err := repo.Memberships(ctx, ids); err != nil {
		t.Fatalf("Memberships: %v", err)
	}
	t.Logf("user %d: %d requests, %d days active", target, usage[target].Requests, usage[target].ActiveDays)
}

func TestPGTimelineSources(t *testing.T) {
	repo := New(openTestDB(t))
	ctx := context.Background()
	w := testWindow()

	page, err := repo.List(ctx, persondirectory.ListQuery{Limit: 5, Window: w, Sort: persondirectory.SortRequests})
	if err != nil || len(page.People) == 0 {
		t.Fatalf("List: %v", err)
	}
	target := page.People[0].ID

	// Each source must execute against the real schema. Emptiness is fine;
	// an error is not.
	if _, err := repo.RequestEvents(ctx, target, w, 20); err != nil {
		t.Fatalf("RequestEvents: %v", err)
	}
	if _, err := repo.AuditEvents(ctx, target, w, 20); err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	if _, err := repo.MembershipEvents(ctx, target, w, 20); err != nil {
		t.Fatalf("MembershipEvents: %v", err)
	}
	// SessionEvents swallows its error by design (Insights tables may be absent),
	// so the assertion is only that it returns.
	_, _ = repo.SessionEvents(ctx, target, w, 20)
}

func TestPGAuditReader(t *testing.T) {
	repo := New(openTestDB(t))

	entries, total, err := repo.ListAudit(context.Background(), persondirectory.AuditQuery{Limit: 5})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if total < int64(len(entries)) {
		t.Fatalf("total %d is smaller than the page it returned (%d)", total, len(entries))
	}
	for _, e := range entries {
		if e.Action == "" {
			t.Fatal("an audit entry came back with no action")
		}
	}
	t.Logf("audit entries: %d total, %d returned", total, len(entries))
}

func TestPGLoginEventsRoundTrip(t *testing.T) {
	db := openTestDB(t)
	repo := New(db)
	ctx := context.Background()

	t.Cleanup(func() {
		db.Exec("DELETE FROM login_events WHERE user_id = ?", syntheticUser)
	})
	db.Exec("DELETE FROM login_events WHERE user_id = ?", syntheticUser)

	now := time.Now().UTC()
	ev := persondirectory.LoginEvent{
		UserID:     syntheticUser,
		OccurredAt: now,
		Method:     persondirectory.MethodSession,
		Provider:   "google",
		IPHash:     persondirectory.HashIP("203.0.113.7"),
		UserAgent:  "Test/1.0",
	}

	wrote, err := repo.RecordLogin(ctx, ev, persondirectory.DedupeWindow)
	if err != nil {
		t.Fatalf("RecordLogin: %v", err)
	}
	if !wrote {
		t.Fatal("the first login was not recorded")
	}

	// A second bootstrap a minute later is the same session, not a new login.
	ev.OccurredAt = now.Add(time.Minute)
	wrote, err = repo.RecordLogin(ctx, ev, persondirectory.DedupeWindow)
	if err != nil {
		t.Fatalf("RecordLogin (second): %v", err)
	}
	if wrote {
		t.Fatal("a repeat inside the dedupe window was recorded as a separate login")
	}

	// Coming back after the window counts again.
	ev.OccurredAt = now.Add(persondirectory.DedupeWindow + time.Minute)
	wrote, err = repo.RecordLogin(ctx, ev, persondirectory.DedupeWindow)
	if err != nil {
		t.Fatalf("RecordLogin (third): %v", err)
	}
	if !wrote {
		t.Fatal("a return after the dedupe window was not recorded")
	}

	events, err := repo.ListLoginEvents(ctx, syntheticUser, now.Add(-time.Hour), now.Add(2*time.Hour), 10)
	if err != nil {
		t.Fatalf("ListLoginEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected two recorded logins, got %d", len(events))
	}
	if !events[0].OccurredAt.After(events[1].OccurredAt) {
		t.Fatal("login history is not newest-first")
	}
	if events[0].IPHash == "203.0.113.7" || events[0].IPHash == "" {
		t.Fatalf("the origin was not stored as a hash: %q", events[0].IPHash)
	}

	counts, err := repo.LoginCounts(ctx, []uint{syntheticUser}, now.Add(-time.Hour), now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("LoginCounts: %v", err)
	}
	if counts[syntheticUser] != 2 {
		t.Fatalf("expected a count of 2, got %d", counts[syntheticUser])
	}

	if _, err := repo.EarliestLogin(ctx); err != nil {
		t.Fatalf("EarliestLogin: %v", err)
	}
}

// TestPGSuspendedFilter pins the Enabled / Disabled predicate against a real
// Postgres, including the two empty-set edge cases that a naive `IN ()` would
// turn into a syntax error or, worse, into "everybody".
func TestPGSuspendedFilter(t *testing.T) {
	repo := New(openTestDB(t))
	ctx := context.Background()
	w := testWindow()

	all, err := repo.List(ctx, persondirectory.ListQuery{Limit: 1, Window: w})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if all.Total < 2 {
		t.Skip("need at least two accounts to exercise the filter")
	}

	// Borrow two real ids to stand in for the suspended set.
	page, err := repo.List(ctx, persondirectory.ListQuery{Limit: 2, Window: w, Sort: persondirectory.SortCreated})
	if err != nil || len(page.People) < 2 {
		t.Fatalf("List: %v", err)
	}
	suspended := []uint{page.People[0].ID, page.People[1].ID}

	yes, no := true, false

	only, err := repo.List(ctx, persondirectory.ListQuery{
		Limit: 10, Window: w, Suspended: &yes, SuspendedIDs: suspended,
	})
	if err != nil {
		t.Fatalf("List(suspended): %v", err)
	}
	if only.Total != 2 {
		t.Fatalf("expected exactly the two supplied ids, got total=%d", only.Total)
	}

	rest, err := repo.List(ctx, persondirectory.ListQuery{
		Limit: 10, Window: w, Suspended: &no, SuspendedIDs: suspended,
	})
	if err != nil {
		t.Fatalf("List(enabled): %v", err)
	}
	// The two halves must partition the whole: this is what makes paging
	// through a filtered directory trustworthy.
	if only.Total+rest.Total != all.Total {
		t.Fatalf("filtered halves do not partition the set: %d + %d != %d",
			only.Total, rest.Total, all.Total)
	}

	// Nothing suspended: "suspended only" is empty, "enabled only" is everyone.
	empty, err := repo.List(ctx, persondirectory.ListQuery{
		Limit: 5, Window: w, Suspended: &yes, SuspendedIDs: nil,
	})
	if err != nil {
		t.Fatalf("List(suspended, empty set): %v", err)
	}
	if empty.Total != 0 {
		t.Fatalf("an empty suspended set must match nobody, got %d", empty.Total)
	}

	everyone, err := repo.List(ctx, persondirectory.ListQuery{
		Limit: 5, Window: w, Suspended: &no, SuspendedIDs: nil,
	})
	if err != nil {
		t.Fatalf("List(enabled, empty set): %v", err)
	}
	if everyone.Total != all.Total {
		t.Fatalf("with nobody suspended every account is enabled: %d != %d",
			everyone.Total, all.Total)
	}

	// The filter must narrow before LIMIT: a one-row page of a two-row
	// filtered set still reports two.
	oneRow, err := repo.List(ctx, persondirectory.ListQuery{
		Limit: 1, Window: w, Suspended: &yes, SuspendedIDs: suspended,
	})
	if err != nil {
		t.Fatalf("List(suspended, limit 1): %v", err)
	}
	if len(oneRow.People) != 1 || oneRow.Total != 2 {
		t.Fatalf("expected 1 row of a 2-row set, got %d rows and total=%d",
			len(oneRow.People), oneRow.Total)
	}
}
