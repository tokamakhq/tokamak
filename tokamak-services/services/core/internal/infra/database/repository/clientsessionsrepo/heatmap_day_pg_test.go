package clientsessionsrepo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

func TestDayHeatmapMatchesHourlyExpansionPostgres(t *testing.T) {
	db := sessionsTestDB(t)
	require.NoError(t, db.Exec(`INSERT INTO organizations(id,public_id,name,slug) VALUES (910001,'org_day_test','Synthetic','day-test')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO users(id,issuer,subject,email,name) VALUES (920001,'synthetic','day-test','day@example.invalid','Synthetic')`).Error)
	anchor := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.Exec(`INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,started_at,last_seen_at)
 SELECT repeat(md5(item::text),2),910001,920001,'codex','day-'||item,
 ?::timestamptz - make_interval(mins => item*37),
 ?::timestamptz + make_interval(mins => item*23)
 FROM generate_series(0,100) item`, anchor, anchor).Error)
	orgID := uint(910001)
	connection, err := db.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	capture := captureBenchmarkSQL(t, db)
	for _, zone := range []string{"UTC", "America/New_York", "Asia/Kathmandu"} {
		t.Run(zone, func(t *testing.T) {
			require.NoError(t, db.Exec(`SELECT set_config('TimeZone', ?, false)`, zone).Error)
			for _, offset := range []int{-720, -345, 0, 345, 840} {
				for _, duration := range []time.Duration{time.Minute, 24 * time.Hour, 72 * time.Hour} {
					query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &orgID}, StartDate: anchor.Add(-duration / 2), EndDate: anchor.Add(duration / 2)}
					capture.statements = nil
					capture.recording = true
					got, err := NewRepository(db).Heatmap(context.Background(), query, clientsessions.GrainDay, offset)
					capture.recording = false
					require.NoError(t, err)
					require.Len(t, capture.statements, 2)
					legacy := strings.ReplaceAll(capture.statements[1].sql, "date_trunc('day'", "date_trunc('hour'")
					legacy = strings.ReplaceAll(legacy, "interval '1 day'", "interval '1 hour'")
					var expected []clientsessions.Cell
					require.NoError(t, db.Raw(legacy, capture.statements[1].args...).Scan(&expected).Error)
					require.Equal(t, expected, got.Cells, "offset=%d duration=%s", offset, duration)
					require.EqualValues(t, 101, got.TotalSessions)
					var plan string
					require.NoError(t, db.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.statements[1].sql, capture.statements[1].args...).Scan(&plan).Error)
					require.Contains(t, plan, "Actual Rows")
				}
			}
		})
	}
}
