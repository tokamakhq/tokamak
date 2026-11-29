package runtime

import "testing"

func TestShouldRun_Core(t *testing.T) {
	if !shouldRun(ModeCore, ownerCore) {
		t.Fatal("core mode must run core-owned jobs")
	}
}

// fakeJob captures Start/Stop calls so the placement can be asserted
// without spinning up the real worker pools.
type fakeJob struct {
	started bool
	stopped bool
}

func (f *fakeJob) Start() { f.started = true }
func (f *fakeJob) Stop()  { f.stopped = true }

func TestRunJob_Skipped(t *testing.T) {
	j := &fakeJob{}
	// Owner != mode means the job is not started and deferred Stop is a no-op.
	stop := runJob(Mode("gateway"), ownerCore, "core-only", j)
	stop()
	if j.started {
		t.Fatal("core-only job started outside core mode")
	}
	if j.stopped {
		t.Fatal("core-only Stop fired when the job was skipped")
	}
}

func TestRunJob_StartedAndStopped(t *testing.T) {
	j := &fakeJob{}
	stop := runJob(ModeCore, ownerCore, "core-only", j)
	if !j.started {
		t.Fatal("core-only job did not start in core mode")
	}
	stop()
	if !j.stopped {
		t.Fatal("core-only Stop did not fire after defer")
	}
}

func TestRunJob_NilJob(t *testing.T) {
	stop := runJob(ModeCore, ownerCore, "nope", nil)
	stop() // must not panic
}

// panicOnUseJob stands in for a real job's nil receiver: every method
// dereferences the pointer, so calling either on nil takes the process down.
// The real jobs do this by touching j.log and j.interval in Start.
type panicOnUseJob struct{ log *string }

func (p *panicOnUseJob) Start() { _ = *p.log }
func (p *panicOnUseJob) Stop()  { _ = *p.log }

// TestRunJob_TypedNilPointerIsNotStarted is the regression guard for the boot
// panic a disabled feature would otherwise cause.
//
// A provider that declines to build its job returns a nil *Job. Assigned into
// the startable interface that is a typed nil: the interface is NOT equal to
// nil, so the old `j == nil` guard let it through and Start dereferenced the nil
// receiver — crashing core at boot precisely because a feature was switched
// OFF. TOKAMAK_BILLING_JOBS_ENABLED=false is exactly that path.
func TestRunJob_TypedNilPointerIsNotStarted(t *testing.T) {
	var absent *panicOnUseJob // nil pointer, non-nil interface once passed

	if isNilJob(absent) {
		t.Fatal("precondition failed: a typed nil is supposed to be a NON-nil interface; " +
			"this test proves nothing if that stops being true")
	}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("runJob started a typed-nil job and panicked: %v", r)
		}
	}()
	stop := runJob(ModeCore, ownerCore, "absent", absent)
	stop()
}

func TestJobIsAbsent(t *testing.T) {
	var nilPtr *fakeJob
	for _, tc := range []struct {
		name string
		job  startable
		want bool
	}{
		{"untyped nil", nil, true},
		{"typed nil pointer", nilPtr, true},
		{"real job", &fakeJob{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := jobIsAbsent(tc.job); got != tc.want {
				t.Fatalf("jobIsAbsent = %v, want %v", got, tc.want)
			}
		})
	}
}

func isNilJob(j startable) bool { return j == nil }
