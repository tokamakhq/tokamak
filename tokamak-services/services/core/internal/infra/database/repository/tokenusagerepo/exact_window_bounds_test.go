package tokenusagerepo

import (
	"strings"
	"testing"
	"time"
)

// The literal edge bounds only narrow the scan: rounded outward to
// microseconds, they must contain the caller's exact half-open window.
func TestEdgeRollupLiteralBoundsContainWindow(t *testing.T) {
	start := time.Date(2026, 10, 1, 12, 3, 7, 123456789, time.UTC)
	end := time.Date(2026, 10, 8, 9, 58, 1, 987654321, time.UTC)
	src := edgeRollup(start, end)
	for _, want := range []string{
		"leading_edge\n WHERE created_at >= '2026-10-01T12:03:07.123456Z'::timestamptz AND created_at < '2026-10-01T12:05:00Z'::timestamptz",
		"trailing_edge\n WHERE created_at >= '2026-10-08T09:55:00Z'::timestamptz AND created_at < '2026-10-08T09:58:01.987655Z'::timestamptz",
		"bucket_time >= '2026-10-01T12:05:00Z'::timestamptz AND bucket_time < '2026-10-08T09:55:00Z'::timestamptz",
	} {
		if !strings.Contains(src.table, want) {
			t.Fatalf("edge fragment lacks bounded range %q:\n%s", want, src.table)
		}
	}
	exact := time.Date(2026, 10, 8, 9, 58, 1, 987654000, time.UTC)
	if !strings.Contains(edgeRollup(start, exact).table, "created_at < '2026-10-08T09:58:01.987654Z'") {
		t.Fatal("a microsecond-exact end must not be widened")
	}
	if edgeRollup(start, start.Add(time.Minute)).table != rawRollup.table {
		t.Fatal("a window without a complete interior bucket must stay raw")
	}
}
