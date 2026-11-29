package capturerepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/infra/database"
)

func captureTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed repository test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "capture_test_" + hex.EncodeToString(raw)
	sep := "?"
	if strings.ContainsRune(dsn, '?') {
		sep = "&"
	}
	db, err := database.Connect(database.Config{DatabaseURL: fmt.Sprintf("%s%ssearch_path=%s", dsn, sep, schema), MaxIdle: 4, MaxOpen: 16, LogLevel: gormlogger.Silent})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := database.AutoMigrate(db, schema); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema))
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func queueExport(t *testing.T, repo *Repository, id string, org uint, at time.Time) {
	t.Helper()
	require.NoError(t, repo.CreateExport(context.Background(), capture.Export{ID: id, OrganizationID: org, Format: capture.FormatATIF,
		Request: capture.ExportRequest{Format: capture.FormatATIF}, StorageProvider: capture.DestinationPlatform}))
	require.NoError(t, repo.db.Exec(`UPDATE capture_exports SET created_at = ? WHERE id = ?`, at, id).Error)
}

// Many workers claiming at once start at most one export per organization,
// and a busy organization does not starve the others.
func TestClaimExportOnePerOrganizationUnderConcurrencyPostgres(t *testing.T) {
	db := captureTestDB(t)
	repo := New(db)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	for round := 0; round < 10; round++ {
		require.NoError(t, db.Exec(`DELETE FROM capture_exports`).Error)
		for i := 0; i < 6; i++ {
			queueExport(t, repo, fmt.Sprintf("cex_a%d_%d", round, i), 1, base.Add(time.Duration(i)*time.Second))
		}
		for i := 0; i < 3; i++ {
			queueExport(t, repo, fmt.Sprintf("cex_b%d_%d", round, i), 2, base.Add(time.Duration(10+i)*time.Second))
		}
		queueExport(t, repo, fmt.Sprintf("cex_c%d", round), 3, base.Add(time.Minute))

		const workers = 12
		var wg sync.WaitGroup
		start := make(chan struct{})
		got := make(chan *capture.Export, workers)
		errs := make(chan error, workers)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				e, err := repo.ClaimExport(ctx, time.Minute)
				if err != nil {
					errs <- err
					return
				}
				got <- e
			}()
		}
		close(start)
		wg.Wait()
		close(got)
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		perOrg := map[uint]int{}
		for e := range got {
			if e != nil {
				perOrg[e.OrganizationID]++
				require.NotNil(t, e.LeaseUntil, "a claim carries its lease")
			}
		}
		for org, n := range perOrg {
			require.LessOrEqual(t, n, 1, "round %d: org %d got %d concurrent claims", round, org, n)
		}
		var running []struct {
			OrganizationID uint
			N              int
		}
		require.NoError(t, db.Raw(`SELECT organization_id, count(*) AS n FROM capture_exports WHERE state = 'running' GROUP BY 1`).Scan(&running).Error)
		for _, r := range running {
			require.Equal(t, 1, r.N, "round %d: org %d has %d running exports", round, r.OrganizationID, r.N)
		}
		// Sequentially, every organization is served: none waits behind org 1.
		for {
			e, err := repo.ClaimExport(ctx, time.Minute)
			require.NoError(t, err)
			if e == nil {
				break
			}
			perOrg[e.OrganizationID]++
		}
		require.Equal(t, map[uint]int{1: 1, 2: 1, 3: 1}, perOrg, "round %d", round)
	}
}

// A lease is a fencing token: once reclaimed, the old holder can neither
// renew nor finish, and the new holder can.
func TestExportLeaseFencingPostgres(t *testing.T) {
	db := captureTestDB(t)
	repo := New(db)
	ctx := context.Background()
	queueExport(t, repo, "cex_fence", 7, time.Now().UTC().Add(-time.Minute))

	first, err := repo.ClaimExport(ctx, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, first)
	renewed, err := repo.RenewExport(ctx, first.ID, *first.LeaseUntil, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	require.True(t, renewed.After(*first.LeaseUntil) || renewed.Equal(*first.LeaseUntil))
	stale, err := repo.RenewExport(ctx, first.ID, first.LeaseUntil.Add(-time.Second), time.Minute)
	require.NoError(t, err)
	require.Nil(t, stale, "a renewal presenting a lease it does not hold is refused")

	// The first worker stalls; its lease runs out and a second one reclaims.
	require.NoError(t, db.Exec(`UPDATE capture_exports SET lease_until = now() - interval '1 second' WHERE id = ?`, first.ID).Error)
	var expired time.Time
	require.NoError(t, db.Raw(`SELECT lease_until FROM capture_exports WHERE id = ?`, first.ID).Scan(&expired).Error)
	second, err := repo.ClaimExport(ctx, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.Equal(t, first.ID, second.ID)

	lost, err := repo.RenewExport(ctx, first.ID, expired, time.Minute)
	require.NoError(t, err)
	require.Nil(t, lost)
	now := time.Now().UTC()
	oldDone := *first
	oldDone.LeaseUntil, oldDone.State, oldDone.FinishedAt, oldDone.Sessions = &expired, "done", &now, 99
	saved, err := repo.FinishExport(ctx, oldDone)
	require.NoError(t, err)
	require.False(t, saved, "the reclaimed worker's finish writes nothing")
	got, err := repo.Export(ctx, 7, first.ID)
	require.NoError(t, err)
	require.Equal(t, "running", got.State)
	require.Zero(t, got.Sessions)

	newDone := *second
	newDone.State, newDone.FinishedAt, newDone.Sessions = "done", &now, 3
	saved, err = repo.FinishExport(ctx, newDone)
	require.NoError(t, err)
	require.True(t, saved)
	got, err = repo.Export(ctx, 7, first.ID)
	require.NoError(t, err)
	require.Equal(t, "done", got.State)
	require.Equal(t, 3, got.Sessions)
	require.Nil(t, got.LeaseUntil)

	saved, err = repo.FinishExport(ctx, newDone)
	require.NoError(t, err)
	require.False(t, saved, "a finished export is not finished twice")
}

// The preview aggregate counts exactly what ExportSessions selects (plus
// max_turns on the folded record count), session_keys included.
func TestPreviewExportAggregatePostgres(t *testing.T) {
	db := captureTestDB(t)
	repo := New(db)
	ctx := context.Background()
	now := time.Now().UTC()
	type sess struct {
		key      string
		org      uint
		records  int
		tags     string
		labels   string
		resolved *bool
		at       time.Time
	}
	yes, no := true, false
	for _, s := range []sess{
		{"s1", 5, 3, "{task:a}", "{}", &yes, now.Add(-time.Hour)},
		{"s2", 5, 10, "{task:a}", "{outcome:fail}", nil, now.Add(-2 * time.Hour)},
		{"s3", 5, 4, "{task:b}", "{}", nil, now.Add(-3 * time.Hour)},
		{"s4", 5, 2, "{task:a}", "{}", &no, now.Add(-40 * 24 * time.Hour)},
		{"s5", 6, 7, "{task:a}", "{}", &yes, now.Add(-time.Hour)},
	} {
		require.NoError(t, db.Exec(`INSERT INTO capture_sessions (organization_id, session_key, record_count, tags, labels, resolved, first_at, last_at)
VALUES (?, ?, ?, ?::text[], ?::text[], ?, ?, ?)`, s.org, s.key, s.records, s.tags, s.labels, s.resolved, s.at, s.at).Error)
	}
	preview := func(req capture.ExportRequest) capture.ExportPreview {
		t.Helper()
		require.NoError(t, req.Validate())
		p, err := repo.PreviewExport(ctx, 5, req)
		require.NoError(t, err)
		rows, err := repo.ExportSessions(ctx, 5, req, 1000)
		require.NoError(t, err)
		var want capture.ExportPreview
		for _, r := range rows {
			if req.Filters.MaxTurns > 0 && r.RecordCount > req.Filters.MaxTurns {
				continue
			}
			want.Sessions++
			want.Steps += r.RecordCount
			if len(r.Labels) > 0 || r.Resolved != nil {
				want.Labelled++
			}
		}
		require.Equal(t, want, p, "the aggregate agrees with the row-by-row count")
		return p
	}
	require.Equal(t, capture.ExportPreview{Sessions: 3, Steps: 17, Labelled: 2}, preview(capture.ExportRequest{}))
	require.Equal(t, capture.ExportPreview{Sessions: 2, Steps: 13, Labelled: 2}, preview(capture.ExportRequest{Tags: []string{"task:a"}}))
	require.Equal(t, capture.ExportPreview{Sessions: 2, Steps: 7, Labelled: 1}, preview(capture.ExportRequest{Filters: capture.ExportFilters{MaxTurns: 5}}))
	require.Equal(t, capture.ExportPreview{Sessions: 1, Steps: 3, Labelled: 1}, preview(capture.ExportRequest{Filters: capture.ExportFilters{ResolvedOnly: true}}))
	require.Equal(t, capture.ExportPreview{Sessions: 1, Steps: 4}, preview(capture.ExportRequest{SessionKeys: []string{"s3", "s5"}}))
	require.Equal(t, capture.ExportPreview{}, preview(capture.ExportRequest{SessionKeys: []string{"nope"}}))
}
