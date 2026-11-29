package insightlinkrepo

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/insightlink"
)

// The scan cursor against PostgreSQL. A quiet tick reads
// only ids above the floor; these prove it never loses a row: ids that commit
// out of order (a real open transaction), backdated rows, Insights switched
// on and off, a backlog larger than one tick, and links deleted after the
// row was examined. Time is moved by ageing the stored cursor, never by
// sleeping.

func p5CursorRow(t testing.TB, db *gorm.DB, org uint, at time.Time) int64 {
	t.Helper()
	return p5LinkUsage(t, db, p5LinkUsageRow{Org: p5LinkOrg(org), Key: p5LinkKeyOne, Client: "claude-code", At: at})
}

type p5CursorStored struct {
	ScanFloor, PendingFloor int64
	OptinFingerprint        string
	UpdatedAt               time.Time
}

func p5CursorRead(t testing.TB, db *gorm.DB) (p5CursorStored, bool) {
	t.Helper()
	var rows []p5CursorStored
	p5LinkOK(t, db.Raw(`SELECT scan_floor, pending_floor, optin_fingerprint, updated_at FROM insights_link_cursor`).Scan(&rows).Error, "read scan cursor")
	if len(rows) == 0 {
		return p5CursorStored{}, false
	}
	return rows[0], true
}

// p5CursorElapse moves the stored cursor's clock back: the commit slack
// (pending) and/or the full-rescan interval (full) have passed.
func p5CursorElapse(t testing.TB, db *gorm.DB, pending, full bool) {
	t.Helper()
	if pending {
		p5LinkOK(t, db.Exec(`UPDATE insights_link_cursor SET pending_at = pending_at - interval '1 hour'`).Error, "age pending floor")
	}
	if full {
		p5LinkOK(t, db.Exec(`UPDATE insights_link_cursor SET full_scan_at = full_scan_at - interval '1 hour'`).Error, "age full scan")
	}
}

// p5CursorSettle lets the slack pass and ticks until the floor reaches the
// highest committed id (at most two promotions), without a full rescan.
func p5CursorSettle(t testing.TB, db *gorm.DB, svc *insightlink.Service) {
	t.Helper()
	top := p5LinkCount(t, db, `SELECT COALESCE(max(id), 0) FROM token_usage`)
	for i := 0; i < 3; i++ {
		if c, ok := p5CursorRead(t, db); ok && c.ScanFloor >= top {
			return
		}
		p5CursorElapse(t, db, true, false)
		if st := p5LinkRun(t, svc); st.FullScan {
			t.Fatalf("settling tick %d ran a full scan", i)
		}
	}
	t.Fatalf("floor did not reach %d", top)
}

func p5CursorLinked(t testing.TB, db *gorm.DB, id int64) bool {
	t.Helper()
	return p5LinkCount(t, db, `SELECT COUNT(*) FROM session_usage_links WHERE token_usage_id = ?`, id) == 1
}

func TestP5LinkCursorQuietTickReadsAboveTheFloorPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	now := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 3; i++ {
		p5CursorRow(t, db, p5LinkOrgOne, now)
	}
	svc := p5LinkService(db, insightlink.Config{})
	if st := p5LinkRun(t, svc); !st.FullScan || st.Linked != 3 {
		t.Fatalf("first tick: %+v", st)
	}
	p5CursorSettle(t, db, svc)
	c, _ := p5CursorRead(t, db)
	probe := newP5LinkProbe(t, db)
	probe.start()
	st := p5LinkRun(t, svc)
	got := probe.stop()
	if st.FullScan || st.Linked != 0 {
		t.Fatalf("quiet tick: %+v", st)
	}
	// Lock, unlock, scan state, Unlinked above the floor, Stale, Sweep; the
	// unmoved cursor is not rewritten.
	if got.total() != 6 || got.writeStmts["insights_link_cursor"] != 0 {
		t.Fatalf("quiet tick statements: %s", got)
	}
	if after, _ := p5CursorRead(t, db); !after.UpdatedAt.Equal(c.UpdatedAt) {
		t.Fatal("a quiet tick rewrote the cursor")
	}
	// Deleting the cursor only costs a full scan.
	p5LinkOK(t, db.Exec(`DELETE FROM insights_link_cursor`).Error, "drop cursor")
	if st := p5LinkRun(t, svc); !st.FullScan || st.Linked != 0 {
		t.Fatalf("after dropping the cursor: %+v", st)
	}
}

// Ids are drawn before their transaction commits. A row whose id is below a
// visible one but whose transaction is still open is not lost: committed
// within the slack it is read by the next incremental scan; committed after
// the floor passed it, by the next full rescan.
func TestP5LinkCursorOutOfOrderCommitsPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	at := time.Now().UTC().Add(-time.Minute)
	p5CursorRow(t, db, p5LinkOrgOne, at)
	svc := p5LinkService(db, insightlink.Config{})
	p5LinkRun(t, svc)
	p5CursorSettle(t, db, svc)

	// Within the slack: A draws an id, B draws a higher one and commits first.
	txA := db.Begin()
	p5LinkOK(t, txA.Error, "begin A")
	a := p5CursorRow(t, txA, p5LinkOrgOne, at)
	b := p5CursorRow(t, db, p5LinkOrgOne, at)
	if b <= a {
		t.Fatalf("ids %d, %d", a, b)
	}
	if st := p5LinkRun(t, svc); st.FullScan || !p5CursorLinked(t, db, b) || p5CursorLinked(t, db, a) {
		t.Fatalf("B committed, A open: %+v", st)
	}
	p5LinkOK(t, txA.Commit().Error, "commit A")
	if st := p5LinkRun(t, svc); st.FullScan || st.Linked != 1 || !p5CursorLinked(t, db, a) {
		t.Fatalf("A committed within the slack must be read incrementally: %+v", st)
	}

	// Past the slack: C stays open while D commits and the floor moves past
	// both.
	txC := db.Begin()
	p5LinkOK(t, txC.Error, "begin C")
	cID := p5CursorRow(t, txC, p5LinkOrgOne, at)
	d := p5CursorRow(t, db, p5LinkOrgOne, at)
	p5LinkRun(t, svc)
	p5CursorSettle(t, db, svc)
	if c, _ := p5CursorRead(t, db); c.ScanFloor < d {
		t.Fatalf("floor %d below %d", c.ScanFloor, d)
	}
	p5LinkOK(t, txC.Commit().Error, "commit C")
	if st := p5LinkRun(t, svc); st.FullScan || p5CursorLinked(t, db, cID) {
		t.Fatalf("an incremental scan reads only above the floor: %+v", st)
	}
	p5CursorElapse(t, db, false, true)
	if st := p5LinkRun(t, svc); !st.FullScan || st.Linked != 1 || !p5CursorLinked(t, db, cID) {
		t.Fatalf("the full rescan must link the late commit: %+v", st)
	}
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM token_usage tu LEFT JOIN session_usage_links l ON l.token_usage_id = tu.id WHERE l.token_usage_id IS NULL`); n != 0 {
		t.Fatalf("%d rows left unlinked", n)
	}
}

// A new id with an old created_at (a late batch, a replay) is above the
// floor, so the next incremental tick reads it; a row older than the
// retention is never read, as before.
func TestP5LinkCursorBackdatedRowsPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	now := time.Now().UTC()
	p5CursorRow(t, db, p5LinkOrgOne, now.Add(-time.Minute))
	svc := p5LinkService(db, insightlink.Config{})
	p5LinkRun(t, svc)
	p5CursorSettle(t, db, svc)
	old := p5CursorRow(t, db, p5LinkOrgOne, now.Add(-80*24*time.Hour))
	expired := p5CursorRow(t, db, p5LinkOrgOne, now.Add(-insightlink.DefaultRetention-time.Hour))
	if st := p5LinkRun(t, svc); st.FullScan || st.Linked != 1 || !p5CursorLinked(t, db, old) || p5CursorLinked(t, db, expired) {
		t.Fatalf("backdated: %+v", st)
	}
}

// Switching Insights on changes the opt-in fingerprint: the next tick is a
// full scan and backfills the organization's rows below the floor. Off is a
// change too, so off-then-on backfills what arrived while it was off.
func TestP5LinkCursorOptInTogglesPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	at := time.Now().UTC().Add(-2 * time.Hour)
	p5CursorRow(t, db, p5LinkOrgOne, at)
	before := p5CursorRow(t, db, p5LinkOrgOff, at)
	svc := p5LinkService(db, insightlink.Config{})
	p5LinkRun(t, svc)
	p5CursorSettle(t, db, svc)
	if c, _ := p5CursorRead(t, db); c.ScanFloor < before || p5CursorLinked(t, db, before) {
		t.Fatalf("setup: floor %d", c.ScanFloor)
	}
	setInsights := func(on bool) {
		p5LinkOK(t, db.Exec(`UPDATE organizations SET enabled_features = jsonb_build_object('insights', ?::boolean) WHERE id = ?`, on, p5LinkOrgOff).Error, "toggle insights")
	}
	setInsights(true)
	if st := p5LinkRun(t, svc); !st.FullScan || st.Linked != 1 || !p5CursorLinked(t, db, before) {
		t.Fatalf("opt-in backfill below the floor: %+v", st)
	}
	if st := p5LinkRun(t, svc); st.FullScan {
		t.Fatalf("the stored fingerprint must now match: %+v", st)
	}

	setInsights(false)
	if st := p5LinkRun(t, svc); !st.FullScan {
		t.Fatalf("opt-out is a change: %+v", st)
	}
	whileOff := p5CursorRow(t, db, p5LinkOrgOff, at)
	if st := p5LinkRun(t, svc); st.FullScan || p5CursorLinked(t, db, whileOff) {
		t.Fatalf("while off: %+v", st)
	}
	p5CursorSettle(t, db, svc) // the floor moves past the skipped row
	setInsights(true)
	if st := p5LinkRun(t, svc); !st.FullScan || !p5CursorLinked(t, db, whileOff) {
		t.Fatalf("re-opt-in backfill: %+v", st)
	}
}

// A backlog larger than one tick's budget leaves the cursor as it was until
// it drains, in full and in incremental mode.
func TestP5LinkCursorBacklogPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	at := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		p5CursorRow(t, db, p5LinkOrgOne, at)
	}
	svc := p5LinkService(db, insightlink.Config{Batch: 2, MaxPasses: 1})
	for tick := 0; tick < 2; tick++ {
		if st := p5LinkRun(t, svc); !st.FullScan || st.Linked != 2 {
			t.Fatalf("backlog tick %d: %+v", tick, st)
		}
		if _, ok := p5CursorRead(t, db); ok {
			t.Fatalf("a cursor was saved with a backlog left (tick %d)", tick)
		}
	}
	if st := p5LinkRun(t, svc); st.Linked != 1 {
		t.Fatalf("drain: %+v", st)
	}
	p5CursorSettle(t, db, svc)
	saved, _ := p5CursorRead(t, db)
	for i := 0; i < 5; i++ {
		p5CursorRow(t, db, p5LinkOrgOne, at)
	}
	for tick := 0; tick < 2; tick++ {
		if st := p5LinkRun(t, svc); st.FullScan || st.Linked != 2 {
			t.Fatalf("incremental backlog tick %d: %+v", tick, st)
		}
		if c, _ := p5CursorRead(t, db); c != saved {
			t.Fatalf("cursor moved with a backlog left: %+v", c)
		}
	}
	if st := p5LinkRun(t, svc); st.Linked != 1 {
		t.Fatalf("incremental drain: %+v", st)
	}
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM token_usage tu LEFT JOIN session_usage_links l ON l.token_usage_id = tu.id WHERE l.token_usage_id IS NULL`); n != 0 {
		t.Fatalf("%d rows left unlinked", n)
	}
}

// A link deleted after its row was examined (client_sessions ON DELETE
// CASCADE) is below the floor: the incremental tick does not see it, the
// periodic full rescan re-links it.
func TestP5LinkCursorCascadedLinkIsRelinkedByRescanPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	sess := p5LinkSession(t, db, p5LinkOrgOne, p5LinkUserOne, p5LinkKeyOne, "sess-cascade", "", base, base.Add(30*time.Minute))
	id := p5LinkUsage(t, db, p5LinkUsageRow{Org: p5LinkOrg(p5LinkOrgOne), Key: p5LinkKeyOne, Client: "claude-code", Session: "sess-cascade", At: base.Add(time.Minute)})
	svc := p5LinkService(db, insightlink.Config{})
	p5LinkRun(t, svc)
	p5CursorSettle(t, db, svc)
	p5LinkOK(t, db.Exec(`DELETE FROM client_sessions WHERE id = ?`, sess).Error, "delete session")
	if p5CursorLinked(t, db, id) {
		t.Fatal("the cascade did not remove the link")
	}
	if st := p5LinkRun(t, svc); st.FullScan || p5CursorLinked(t, db, id) {
		t.Fatalf("incremental: %+v", st)
	}
	p5CursorElapse(t, db, false, true)
	if st := p5LinkRun(t, svc); !st.FullScan || !p5CursorLinked(t, db, id) {
		t.Fatalf("rescan: %+v", st)
	}
}
