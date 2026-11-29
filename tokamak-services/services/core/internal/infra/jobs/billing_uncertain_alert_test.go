package jobs

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

// captureLine runs one log call and returns the single JSON record it wrote.
func captureLine(t *testing.T, emit func(zerolog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	emit(zerolog.New(&buf))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("expected exactly one log line, got %d:\n%s", len(lines), buf.String())
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("log line is not JSON: %v\n%s", err, lines[0])
	}
	return m
}

// TestUncertainBacklogRaisesExactlyOneAlert pins the division of labour between
// the two jobs that observe the same standing UNCERTAIN count: the settlement
// finalizer raises the AT-11 open alert at error level, and the admission
// reaper reports the same fact at warn instead of raising a second one. Two
// error lines per tick for one condition is what made core's error log
// unreadable in staging.
func TestUncertainBacklogRaisesExactlyOneAlert(t *testing.T) {
	seen := captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogSeen(l, 3) })
	alert := captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogAlert(l, 3, 3) })

	if seen["level"] != "warn" {
		t.Fatalf("admission reaper level = %v, want warn", seen["level"])
	}
	if alert["level"] != "error" {
		t.Fatalf("settlement finalizer level = %v, want error", alert["level"])
	}

	// Both still name the condition, so a search for it finds either pass.
	for name, line := range map[string]map[string]any{"reaper": seen, "finalizer": alert} {
		msg, _ := line["message"].(string)
		if !strings.Contains(msg, "UNCERTAIN and holding customer credit") {
			t.Fatalf("%s line no longer names the condition: %s", name, msg)
		}
	}
}

// TestUncertainAlertsDoNotClaimTheFinalizerIsMissing: the reaper's old text
// asserted "no finalizer exists until PR C2, so these require operator
// attention" long after the finalizer shipped and began deferring exactly these
// rows. An alert that repeats a falsehood about the system's own state stops
// being read.
func TestUncertainAlertsDoNotClaimTheFinalizerIsMissing(t *testing.T) {
	lines := []map[string]any{
		captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogSeen(l, 1) }),
		captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogAlert(l, 1, 0) }),
	}
	for _, line := range lines {
		msg, _ := line["message"].(string)
		for _, stale := range []string{"no finalizer exists", "PR C2", "require operator attention"} {
			if strings.Contains(msg, stale) {
				t.Fatalf("alert still claims %q: %s", stale, msg)
			}
		}
	}
}

// TestUncertainAlertCarriesTheCountsThatSeparateTheCauses: the backlog count
// alone cannot tell a protocol that is working from one that is stuck, so the
// alert reports what the pass deferred alongside it.
func TestUncertainAlertCarriesTheCountsThatSeparateTheCauses(t *testing.T) {
	waiting := captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogAlert(l, 3, 3) })
	if waiting["uncertain"] != float64(3) || waiting["deferred"] != float64(3) {
		t.Fatalf("waiting-on-evidence alert = %v, want uncertain=3 deferred=3", waiting)
	}
	stuck := captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogAlert(l, 3, 0) })
	if stuck["uncertain"] != float64(3) || stuck["deferred"] != float64(0) {
		t.Fatalf("stuck alert = %v, want uncertain=3 deferred=0", stuck)
	}
	if seen := captureLine(t, func(l zerolog.Logger) { reportUncertainBacklogSeen(l, 7) }); seen["uncertain"] != float64(7) {
		t.Fatalf("reaper line lost its count: %v", seen)
	}
}
