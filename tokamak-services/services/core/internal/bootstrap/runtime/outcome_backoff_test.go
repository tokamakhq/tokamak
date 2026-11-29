package runtime

import (
	"testing"
	"time"
)

func TestOutcomeReconciliationBackoffAndRecovery(t *testing.T) {
	delay := 5 * time.Second
	for _, want := range []time.Duration{10, 20, 40, 80, 160, 300, 300} {
		delay = nextOutcomeReconcileDelay(delay, true)
		if delay != want*time.Second {
			t.Fatalf("delay=%s want=%s", delay, want*time.Second)
		}
	}
	delay = nextOutcomeReconcileDelay(delay, false)
	if delay != 5*time.Second {
		t.Fatal("success did not reset retry delay")
	}
	if nextOutcomeReconcileDelay(delay, true) != 10*time.Second {
		t.Fatal("new failure did not restart backoff")
	}
}
