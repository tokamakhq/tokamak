package jobs

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/orgprovisioning"
)

func testJobLogger() zerolog.Logger { return zerolog.New(io.Discard) }

// panickingIntentClient stands in for the one malformed intent that takes a
// cycle down. The driver calls List first, so the panic happens inside
// RunOnce with nothing else mocked out.
type panickingIntentClient struct{ calls atomic.Int64 }

func (p *panickingIntentClient) EnsureIntentForUser(context.Context, uint) (orgprovisioning.Intent, error) {
	return orgprovisioning.Intent{}, nil
}

func (p *panickingIntentClient) List(context.Context, orgprovisioning.State, int) ([]orgprovisioning.Intent, error) {
	p.calls.Add(1)
	panic("malformed intent: nil map write")
}

func (p *panickingIntentClient) Transition(context.Context, string, orgprovisioning.TransitionRequest) (orgprovisioning.Intent, error) {
	return orgprovisioning.Intent{}, nil
}

// stubProvisioner exists only so Driver.Configured() is true; it is never
// reached, because List panics first.
type stubProvisioner struct{}

func (stubProvisioner) EnsurePersonalOrg(context.Context, string, uint, uint) (orgprovisioning.OrgView, error) {
	return orgprovisioning.OrgView{}, nil
}

func (stubProvisioner) OrgByID(context.Context, uint) (orgprovisioning.OrgView, bool, error) {
	return orgprovisioning.OrgView{}, false, nil
}

// syncWriter makes a bytes.Buffer safe to read while the drive loop writes.
type syncWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestDriveRecoversLogsAndCountsAPanic.
//
// The loop runs in its own goroutine, and a panic in a goroutine cannot be
// recovered by anyone else — it takes the WHOLE CORE PROCESS down, including the
// traffic core is serving, because one provisioning intent was malformed.
// Skipping a 15-second cycle is strictly better, and the intent is still there
// next tick so nothing is dropped.
//
// The recovery must not be a bare `recover()` either. A loop that panics every
// cycle is a total outage of provisioning wearing the costume of a healthy
// process, so the assertions below are three: it survived, it was COUNTED, and
// it was LOGGED at error level with the panic value and a stack.
func TestDriveRecoversLogsAndCountsAPanic(t *testing.T) {
	out := &syncWriter{}
	client := &panickingIntentClient{}
	driver := orgprovisioning.NewDriver(client, stubProvisioner{}, nil, nil, 0, zerolog.New(out))
	job := NewOrgProvisioningDriverJob(driver, true, time.Hour, zerolog.New(out))

	// Called directly: if drive() re-panics, this test binary dies, which is
	// exactly the production failure being pinned.
	job.drive()

	if got := client.calls.Load(); got != 1 {
		t.Fatalf("driver called %d times, want 1 — the panic must have been raised inside the cycle", got)
	}
	if got := job.PanicCount(); got != 1 {
		t.Errorf("PanicCount() = %d, want 1 — a recovered panic that is not counted is a silent outage", got)
	}

	logged := out.String()
	if !strings.Contains(logged, `"level":"error"`) {
		t.Errorf("panic was not logged at error level; log was:\n%s", logged)
	}
	if !strings.Contains(logged, "malformed intent") {
		t.Errorf("the panic VALUE was not logged, so an operator cannot tell what failed; log was:\n%s", logged)
	}
	// A `"stack"` KEY proves nothing — an empty string would satisfy it. The
	// stack has to actually locate the panic, so it must name this job's file.
	if !strings.Contains(logged, "org_provisioning_driver_job.go") {
		t.Errorf("the logged stack does not reach this job, so the panic cannot be located; log was:\n%s", logged)
	}
	if !strings.Contains(logged, `"panics_total":1`) {
		t.Errorf("the running panic count was not logged; log was:\n%s", logged)
	}
}

// TestTheLoopSurvivesRepeatedPanics is the half a single drive() call cannot
// show: the TICKER keeps firing. A recover that contained the panic but left the
// goroutine dead would pass the test above and still leave provisioning silently
// stopped for the life of the process.
func TestTheLoopSurvivesRepeatedPanics(t *testing.T) {
	client := &panickingIntentClient{}
	driver := orgprovisioning.NewDriver(client, stubProvisioner{}, nil, nil, 0, testJobLogger())
	job := NewOrgProvisioningDriverJob(driver, true, time.Millisecond, testJobLogger())

	job.Start()
	defer job.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for job.PanicCount() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the loop stopped after %d panics; a cycle panic must skip the cycle, not end the loop", job.PanicCount())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDisabledJobNeverStartsAndStopsCleanly. The job is wired
// unconditionally so a misconfigured deployment gets a log line rather than
// silence, which means Stop() runs (via runJob's defer) for a job whose Start
// declined. A close of an already-closed channel there would panic the whole
// process at shutdown.
func TestDisabledJobNeverStartsAndStopsCleanly(t *testing.T) {
	job := NewOrgProvisioningDriverJob(nil, false, 0, testJobLogger())
	job.Start()
	job.Stop()
	job.Stop() // idempotent: runJob's defer plus an explicit stop
}

// TestEnabledButUnconfiguredJobDoesNotStart: an operator asked for
// provisioning and the client is unwired. The job must refuse to loop (every
// cycle would fail) while still being stoppable.
func TestEnabledButUnconfiguredJobDoesNotStart(t *testing.T) {
	driver := orgprovisioning.NewDriver(nil, nil, nil, nil, 0, testJobLogger())
	job := NewOrgProvisioningDriverJob(driver, true, time.Millisecond, testJobLogger())
	job.Start()
	job.Stop()
}

func TestJobIntervalFallsBackToADefault(t *testing.T) {
	job := NewOrgProvisioningDriverJob(nil, true, 0, testJobLogger())
	if job.interval <= 0 {
		t.Fatalf("interval = %s, want a positive default", job.interval)
	}
	// PP-5's deadline is 15 minutes; a poll period near it would spend the
	// whole budget on latency.
	if job.interval >= 15*time.Minute {
		t.Errorf("interval = %s, too coarse for a 15-minute provisioning deadline", job.interval)
	}
}
