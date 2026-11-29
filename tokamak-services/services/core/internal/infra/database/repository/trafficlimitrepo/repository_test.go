package trafficlimitrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/infra/database"
)

func testDB(t testing.TB) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "traffic_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := database.Connect(database.Config{DatabaseURL: dsn + sep + "search_path=" + schema, MaxOpen: 24, MaxIdle: 4, LogLevel: gormlogger.Silent})
	if err != nil {
		t.Fatal(err)
	}
	if err = database.AutoMigrate(db, schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(fmt.Sprintf(`DROP SCHEMA %q CASCADE`, schema)); raw, _ := db.DB(); _ = raw.Close() })
	return db
}
func TestReplicasShareCapacityAcrossKeysAndRecover(t *testing.T) {
	db := testDB(t)
	repoA, repoB := New(db.Session(&gorm.Session{NewDB: true})), New(db.Session(&gorm.Session{NewDB: true}))
	ctx := context.Background()
	org := trafficlimit.Bucket{Key: "organization:1", Limit: trafficlimit.Limit{Concurrent: 4}}
	var admitted atomic.Int32
	var wg sync.WaitGroup
	var ids []string
	var mu sync.Mutex
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			repo := repoA
			if i%2 != 0 {
				repo = repoB
			}
			id := uuid.NewString()
			err := repo.Acquire(ctx, id, []trafficlimit.Bucket{org, {Key: fmt.Sprintf("key:%d", i)}}, 20, time.Minute)
			if err == nil {
				admitted.Add(1)
				mu.Lock()
				ids = append(ids, id)
				mu.Unlock()
				return
			}
			var refusal *trafficlimit.Refusal
			if !errors.As(err, &refusal) {
				t.Errorf("admission: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if admitted.Load() != 4 {
		t.Fatalf("shared cap admitted %d", admitted.Load())
	}
	for _, id := range ids {
		if err := repoA.Release(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := repoB.Release(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.NewString()
	if err := repoB.Acquire(ctx, id, []trafficlimit.Bucket{org}, 20, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := repoA.Renew(ctx, id, time.Minute); err != nil {
		t.Fatal(err)
	}
	db.Exec(`UPDATE inference_capacity_leases SET expires_at=now()-interval '1 second' WHERE lease_id=?`, id)
	if err := repoA.Renew(ctx, id, time.Minute); err == nil {
		t.Fatal("expired lease resurrected")
	}
	if err := repoA.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{org}, 20, time.Minute); err != nil {
		t.Fatal("crashed lease did not recover", err)
	}
}
func TestAtomicRateWindowsCooldownAndRollback(t *testing.T) {
	db := testDB(t)
	a, b := New(db), New(db.Session(&gorm.Session{NewDB: true}))
	ctx := context.Background()
	buckets := []trafficlimit.Bucket{{Key: "provider:shared", Limit: trafficlimit.Limit{RPM: 2, TPM: 100}}, {Key: "account:shared", Limit: trafficlimit.Limit{Concurrent: 1}}}
	first := uuid.NewString()
	if err := a.Acquire(ctx, first, buckets, 60, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := b.Acquire(ctx, uuid.NewString(), buckets, 60, time.Minute); err == nil {
		t.Fatal("capacity ignored")
	}
	_ = a.Release(ctx, first)
	if err := b.Acquire(ctx, uuid.NewString(), buckets, 41, time.Minute); err == nil {
		t.Fatal("TPM ignored")
	}
	var count int64
	db.Raw(`SELECT requests FROM inference_capacity_windows WHERE scope_key='provider:shared'`).Scan(&count)
	if count != 1 {
		t.Fatal("refused admission partially consumed rate", count)
	}
	second := uuid.NewString()
	if err := b.Acquire(ctx, second, buckets, 40, time.Minute); err != nil {
		t.Fatal(err)
	}
	_ = b.Release(ctx, second)
	if err := a.Acquire(ctx, uuid.NewString(), buckets, 0, time.Minute); err == nil {
		t.Fatal("RPM ignored")
	}
	if err := a.Cooldown(ctx, []string{"provider:other"}, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	var refusal *trafficlimit.Refusal
	err := b.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{{Key: "provider:other"}}, 0, time.Minute)
	if !errors.As(err, &refusal) || refusal.Code != "upstream_cooldown" || refusal.RetryAfter < 1 {
		t.Fatalf("cooldown: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = a.Acquire(canceled, uuid.NewString(), []trafficlimit.Bucket{{Key: "key:cancelled"}}, 0, time.Minute); err == nil {
		t.Fatal("canceled acquisition succeeded")
	}
}

// TestSwitchesSuppressTheRefusalButNotTheAccounting is the test that matters
// for the kill switches: an operator throws one mid-incident and needs traffic
// to flow, but the counters must keep telling the truth so that turning it back
// on resumes against real state rather than a blind spot.
func TestSwitchesSuppressTheRefusalButNotTheAccounting(t *testing.T) {
	db := testDB(t)
	repo := New(db)
	ctx := context.Background()

	off := trafficlimit.Enforcement{DisableCooldown: true, DisableConcurrency: true, DisableRate: true}

	t.Run("cooldown", func(t *testing.T) {
		key := "provider:cooled"
		if err := repo.Cooldown(ctx, []string{key}, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		var refusal *trafficlimit.Refusal
		err := repo.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{{Key: key}}, 0, time.Minute)
		if !errors.As(err, &refusal) || refusal.Code != "upstream_cooldown" {
			t.Fatalf("enforced: %v, want upstream_cooldown", err)
		}

		id := uuid.NewString()
		if err := repo.Acquire(ctx, id, []trafficlimit.Bucket{{Key: key, Enforcement: trafficlimit.Enforcement{DisableCooldown: true}}}, 0, time.Minute); err != nil {
			t.Fatalf("the switch is off but the cooldown still refused: %v", err)
		}
		_ = repo.Release(ctx, id)

		// The cooldown row is untouched, so flipping the switch back refuses
		// again immediately — no window where the parked scope is forgotten.
		err = repo.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{{Key: key}}, 0, time.Minute)
		if !errors.As(err, &refusal) || refusal.Code != "upstream_cooldown" {
			t.Fatalf("re-enabled: %v, want upstream_cooldown again", err)
		}
	})

	t.Run("concurrency", func(t *testing.T) {
		bucket := trafficlimit.Bucket{Key: "organization:conc", Limit: trafficlimit.Limit{Concurrent: 1}}
		held := uuid.NewString()
		if err := repo.Acquire(ctx, held, []trafficlimit.Bucket{bucket}, 0, time.Minute); err != nil {
			t.Fatal(err)
		}
		var refusal *trafficlimit.Refusal
		err := repo.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{bucket}, 0, time.Minute)
		if !errors.As(err, &refusal) || refusal.Code != "concurrency_limit" {
			t.Fatalf("enforced: %v, want concurrency_limit", err)
		}

		relaxed := bucket
		relaxed.Enforcement = off
		admitted := uuid.NewString()
		if err := repo.Acquire(ctx, admitted, []trafficlimit.Bucket{relaxed}, 0, time.Minute); err != nil {
			t.Fatalf("the switch is off but concurrency still refused: %v", err)
		}

		// The lease was still recorded. If it were not, the limit would look
		// satisfiable the moment the switch went back on.
		var active int64
		db.Raw(`SELECT count(*) FROM inference_capacity_leases WHERE scope_key='organization:conc' AND expires_at>clock_timestamp()`).Scan(&active)
		if active != 2 {
			t.Fatalf("active leases = %d, want 2 — admission while the switch was off was not accounted for", active)
		}
		_ = repo.Release(ctx, held)
		_ = repo.Release(ctx, admitted)
	})

	t.Run("rate", func(t *testing.T) {
		bucket := trafficlimit.Bucket{Key: "organization:rate", Limit: trafficlimit.Limit{RPM: 1}}
		first := uuid.NewString()
		if err := repo.Acquire(ctx, first, []trafficlimit.Bucket{bucket}, 0, time.Minute); err != nil {
			t.Fatal(err)
		}
		_ = repo.Release(ctx, first)
		var refusal *trafficlimit.Refusal
		err := repo.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{bucket}, 0, time.Minute)
		if !errors.As(err, &refusal) || refusal.Code != "rate_limit" {
			t.Fatalf("enforced: %v, want rate_limit", err)
		}

		relaxed := bucket
		relaxed.Enforcement = off
		admitted := uuid.NewString()
		if err := repo.Acquire(ctx, admitted, []trafficlimit.Bucket{relaxed}, 0, time.Minute); err != nil {
			t.Fatalf("the switch is off but the rate limit still refused: %v", err)
		}
		_ = repo.Release(ctx, admitted)

		var requests int64
		db.Raw(`SELECT requests FROM inference_capacity_windows WHERE scope_key='organization:rate' AND window_start=date_trunc('minute',now())`).Scan(&requests)
		if requests != 2 {
			t.Fatalf("requests counted = %d, want 2 — the window did not record the admitted request", requests)
		}
	})

	t.Run("one switch does not open the others", func(t *testing.T) {
		// The likeliest real mistake: reaching for the cooldown switch during a
		// 429 storm and accidentally lifting our own limits too.
		bucket := trafficlimit.Bucket{
			Key:         "organization:onlycooldown",
			Limit:       trafficlimit.Limit{Concurrent: 1},
			Enforcement: trafficlimit.Enforcement{DisableCooldown: true},
		}
		held := uuid.NewString()
		if err := repo.Acquire(ctx, held, []trafficlimit.Bucket{bucket}, 0, time.Minute); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = repo.Release(ctx, held) }()
		var refusal *trafficlimit.Refusal
		err := repo.Acquire(ctx, uuid.NewString(), []trafficlimit.Bucket{bucket}, 0, time.Minute)
		if !errors.As(err, &refusal) || refusal.Code != "concurrency_limit" {
			t.Fatalf("disabling the cooldown also lifted concurrency: %v", err)
		}
	})
}
