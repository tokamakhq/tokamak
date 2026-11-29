package clientsessionsrepo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

func TestReconciliationCountsPostgres(t *testing.T) {
	db := sessionsTestDB(t)
	if err := db.Exec(`INSERT INTO organizations(public_id,name,slug) VALUES ('org_gaps','Gaps','gaps')`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO users(issuer,subject,email,name) VALUES ('test','gaps','gaps@example.invalid','Gaps')`).Error; err != nil {
		t.Fatal(err)
	}
	var orgID, userID uint
	db.Raw(`SELECT id FROM organizations WHERE public_id='org_gaps'`).Scan(&orgID)
	db.Raw(`SELECT id FROM users WHERE subject='gaps'`).Scan(&userID)
	now := time.Now().UTC()
	for index, counts := range [][2]int{{0, 2}, {3, 2}, {4, 0}, {0, 0}} {
		if err := db.Exec(`INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,started_at,last_seen_at,events,metered_requests)
 VALUES (?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("%064d", index), orgID, userID, "codex", fmt.Sprint(index), now, now, counts[0], counts[1]).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := NewRepository(db)
	query := tokenusage.AnalyticsQuery{StartDate: now.Add(-time.Hour), EndDate: now.Add(time.Hour), Scope: tokenusage.AnalyticsScope{OrganizationID: &orgID}}
	summary, err := repo.Summary(context.Background(), query, now)
	if err != nil {
		t.Fatal(err)
	}
	want := clientsessions.Reconciliation{UsageSessions: 2, UsageWithoutTelemetry: 1, TelemetrySessions: 2, TelemetryWithoutUsage: 1}
	if summary.Reconciliation != want {
		t.Fatalf("counts: %+v, want %+v", summary.Reconciliation, want)
	}
	for _, scope := range []tokenusage.AnalyticsScope{{OrganizationID: &orgID, UserID: "999999"}, {}} {
		query.Scope = scope
		summary, err = repo.Summary(context.Background(), query, now)
		if err != nil || summary.Reconciliation != (clientsessions.Reconciliation{}) {
			t.Fatalf("scope/opt-in leak: %+v, %v", summary, err)
		}
	}
	query.Scope = tokenusage.AnalyticsScope{OrganizationID: &orgID}
	query.StartDate = now.Add(2 * time.Hour)
	query.EndDate = now.Add(3 * time.Hour)
	summary, err = repo.Summary(context.Background(), query, now)
	if err != nil || summary.Reconciliation != (clientsessions.Reconciliation{}) {
		t.Fatalf("window leak: %+v, %v", summary, err)
	}
}
