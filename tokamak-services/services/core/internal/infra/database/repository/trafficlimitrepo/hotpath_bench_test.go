package trafficlimitrepo

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/trafficlimit"
)

// The capacity transaction's cost on the hot path.
//
// Both run against a real Postgres (TOKAMAK_CORE_TEST_DB_DSN) and skip
// without one:
//
//	TOKAMAK_CORE_TEST_DB_DSN=postgres://... go test -run TestAcquireStatementCount -v ./internal/infra/database/repository/trafficlimitrepo/
//	TOKAMAK_CORE_TEST_DB_DSN=postgres://... go test -run '^$' -bench BenchmarkAcquireRelease ./internal/infra/database/repository/trafficlimitrepo/
//
// The benchmark runs the pre-B13 statement-per-bucket Acquire (legacy) and
// the set-based one side by side, and reports p50/p95 per acquire as custom
// metrics, with
// several goroutines sharing the organization bucket so the advisory lock is
// actually contended (which is where fewer round trips under the lock pay).

// statementCounter is a gorm logger that counts every statement gorm runs.
// BEGIN and COMMIT are not traced by gorm, so callers add them.
type statementCounter struct {
	gormlogger.Interface
	n atomic.Int64
}

func (s *statementCounter) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	s.n.Add(1)
}

func (s *statementCounter) LogMode(gormlogger.LogLevel) gormlogger.Interface { return s }

func hotPathBuckets(n int, tag string) []trafficlimit.Bucket {
	names := []string{"organization", "user", "team", "key"}
	out := make([]trafficlimit.Bucket, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, trafficlimit.Bucket{
			Key:   fmt.Sprintf("%s:%s", names[i], tag),
			Limit: trafficlimit.Limit{Concurrent: 1 << 20, RPM: 1 << 40, TPM: 1 << 50},
		})
	}
	return out
}

// TestAcquireStatementCount pins how many statements one admission costs.
// The number is the whole point of B13, so a regression shows up as a test
// failure rather than as a slower p95 nobody measures.
func TestAcquireStatementCount(t *testing.T) {
	db := testDB(t)
	for _, n := range []int{1, 3, 4} {
		counter := &statementCounter{Interface: gormlogger.Discard}
		repo := New(db.Session(&gorm.Session{NewDB: true, Logger: counter}))
		ctx := context.Background()
		id := uuid.NewString()
		if err := repo.Acquire(ctx, id, hotPathBuckets(n, "count"), 10, time.Minute); err != nil {
			t.Fatal(err)
		}
		acquire := counter.n.Load() + 2 // BEGIN + COMMIT
		counter.n.Store(0)
		if err := repo.Release(ctx, id); err != nil {
			t.Fatal(err)
		}
		release := counter.n.Load()
		t.Logf("%d buckets: %d statements per acquire (incl. BEGIN/COMMIT), %d on release", n, acquire, release)
		if acquire > maxAcquireStatements {
			t.Fatalf("%d buckets: %d statements per acquire, want at most %d", n, acquire, maxAcquireStatements)
		}
		if release != 1 {
			t.Fatalf("release ran %d statements, want 1", release)
		}
	}
}

func BenchmarkAcquireRelease(b *testing.B) {
	db := testDB(b)
	impls := []struct {
		name    string
		acquire func(*Repository, context.Context, string, []trafficlimit.Bucket, int64, time.Duration) error
	}{
		{"legacy", legacyAcquire},
		{"setbased", (*Repository).Acquire},
	}
	for _, impl := range impls {
		for _, n := range []int{3, 4} {
			for _, workers := range []int{1, 8} {
				b.Run(fmt.Sprintf("%s/buckets=%d/workers=%d", impl.name, n, workers), func(b *testing.B) {
					repo := New(db)
					ctx := context.Background()
					var (
						mu    sync.Mutex
						lat   = make([]time.Duration, 0, b.N)
						wg    sync.WaitGroup
						next  atomic.Int64
						first error
					)
					b.ResetTimer()
					for w := 0; w < workers; w++ {
						wg.Add(1)
						go func(w int) {
							defer wg.Done()
							// Every worker shares the organization bucket (index 0),
							// so its advisory lock is contended; the rest are its own.
							buckets := hotPathBuckets(n, fmt.Sprintf("w%d", w))
							buckets[0].Key = "organization:shared"
							for next.Add(1) <= int64(b.N) {
								id := uuid.NewString()
								start := time.Now()
								err := impl.acquire(repo, ctx, id, buckets, 10, time.Minute)
								d := time.Since(start)
								if err != nil {
									mu.Lock()
									if first == nil {
										first = err
									}
									mu.Unlock()
									return
								}
								_ = repo.Release(ctx, id)
								mu.Lock()
								lat = append(lat, d)
								mu.Unlock()
							}
						}(w)
					}
					wg.Wait()
					b.StopTimer()
					if first != nil {
						b.Fatal(first)
					}
					sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
					if len(lat) > 0 {
						b.ReportMetric(float64(lat[len(lat)/2].Microseconds()), "p50-us")
						b.ReportMetric(float64(lat[len(lat)*95/100].Microseconds()), "p95-us")
					}
				})
			}
		}
	}
}

// maxAcquireStatements is the ceiling TestAcquireStatementCount enforces.
const maxAcquireStatements = 4
