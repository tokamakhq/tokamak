package clienttelemetryrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
	"tokamak/core/internal/domain/clienttelemetry"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func telemetryTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed repository test")
	}

	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate schema suffix: %v", err)
	}
	schema := "tool_test_" + hex.EncodeToString(raw)

	sep := "?"
	if containsRune(dsn, '?') {
		sep = "&"
	}
	db, err := database.Connect(database.Config{
		DatabaseURL: fmt.Sprintf("%s%ssearch_path=%s", dsn, sep, schema),
		MaxIdle:     2,
		MaxOpen:     4,
		LogLevel:    gormlogger.Silent,
	})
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

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

func TestAuthenticatedReplayAndAtomicFailurePostgres(t *testing.T) {
	db := telemetryTestDB(t)
	if err := db.Exec(`INSERT INTO organizations(public_id,name,slug) VALUES('org_telemetry_test','Telemetry test','telemetry-test')`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO users(issuer,subject,email,name) VALUES('test','telemetry-test','test@example.invalid','Test')`).Error; err != nil {
		t.Fatal(err)
	}
	var org, user uint
	db.Raw(`SELECT id FROM organizations WHERE public_id='org_telemetry_test'`).Scan(&org)
	db.Raw(`SELECT id FROM users WHERE subject='telemetry-test'`).Scan(&user)
	service := clienttelemetry.NewService(NewRepository(db))
	scope := clienttelemetry.Scope{UserID: user, OrganizationID: &org}
	events := []clienttelemetry.Event{{ID: "same-export", Signal: "logs", Client: "codex-cli", Name: "codex.event", Operation: "unknown", OccurredAt: time.Now(), Data: json.RawMessage(`{}`)}}
	for i := 0; i < 2; i++ {
		if err := service.Ingest(context.Background(), scope, events); err != nil {
			t.Fatal(err)
		}
	}
	var count int64
	db.Table("client_telemetry_events").Count(&count)
	if count != 1 {
		t.Fatalf("replay inserted %d events", count)
	}
	events[0].ID = "new-export"
	events = append(events, clienttelemetry.Event{ID: "invalid", Signal: "not-a-signal", Data: json.RawMessage(`{}`)})
	if err := service.Ingest(context.Background(), scope, events); err == nil {
		t.Fatal("invalid batch accepted")
	}
	db.Table("client_telemetry_events").Count(&count)
	if count != 1 {
		t.Fatal("partial transaction committed")
	}
	db.Table("token_usage").Count(&count)
	if count != 0 {
		t.Fatal("client activity created financial usage")
	}
}

// Exercise PostgreSQL grouping sets and GORM scanning without financial writes.
// This temporary query fixture shadows token_usage on this transaction only.
func TestToolInferenceTotalsAndGroupsPostgres(t *testing.T) {
	db := telemetryTestDB(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	if err := tx.Exec(`CREATE TEMP TABLE token_usage (
 user_id bigint, organization_id bigint, api_key_id text, client_name text,
 created_at timestamptz, source text, total_tokens bigint, estimated_cost_usd numeric,
 settled_at timestamptz, status int, error_class text, usage_reported boolean, duration_ms double precision
 ) ON COMMIT DROP`).Error; err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC()
	start := end.Add(-time.Hour)
	if err := tx.Exec(`INSERT INTO token_usage VALUES
 (1,8,'a','claude',?,'proxy',10,0.123456789012,NULL,200,NULL,true,100),
 (1,8,'b','codex',?,'passthrough',20,0.2,NULL,500,NULL,true,200),
 (2,8,'c','unrecognized',?,'image',30,0.3,NULL,NULL,NULL,false,NULL),
 (2,8,'c','claude',?,'otlp',9999,9999,NULL,200,NULL,true,1),
 (3,9,'d','claude',?,'proxy',9999,9999,NULL,200,NULL,true,1)`, start, start, start, start, start).Error; err != nil {
		t.Fatal(err)
	}
	org := uint(8)
	repo := tokenusagerepo.NewToolInsightsRepository(tx)
	q := tokenusage.AnalyticsQuery{StartDate: start, EndDate: end, Scope: tokenusage.AnalyticsScope{OrganizationID: &org}}
	totals, rows, err := repo.Inference(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if totals.Requests != 3 || totals.ActiveOwners != 2 || totals.ActiveKeys != 3 || totals.Tokens != 60 || totals.UsageCostUSD.String() != "0.623456789012" || totals.KnownStatus != 2 || totals.Failed != 1 || len(rows) != 3 {
		t.Fatalf("incorrect scoped totals: %+v; rows: %+v", totals, rows)
	}
	for i, name := range []string{"claude-code", "codex-cli", "unknown"} {
		if rows[i].Client != name || rows[i].Requests != 1 || rows[i].ActiveOwners != 1 {
			t.Fatalf("incorrect tool group: %+v", rows[i])
		}
	}
	q.StartDate = end
	q.EndDate = end.Add(time.Hour)
	totals, rows, err = repo.Inference(context.Background(), q)
	if err != nil || totals.Requests != 0 || len(rows) != 0 {
		t.Fatalf("empty grouping: %+v %+v %v", totals, rows, err)
	}
}
