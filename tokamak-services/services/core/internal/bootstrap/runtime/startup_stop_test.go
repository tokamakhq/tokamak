package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// A startup step cancelled by the shutdown signal is a clean stop; the same
// error without the signal, or any other error, is still a failure.
func TestStoppedDuringStartup(t *testing.T) {
	stopped, stop := context.WithCancel(context.Background())
	stop()
	running := context.Background()

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"signal cancelled the step", stopped, fmt.Errorf("ready: %w", context.Canceled), true},
		{"cancelled without a signal", running, context.Canceled, false},
		{"real failure during shutdown", stopped, errors.New("relation usage_journal_entries does not exist"), false},
		{"timeout is a failure", stopped, context.DeadlineExceeded, false},
	}
	for _, c := range cases {
		if got := stoppedDuringStartup(c.ctx, c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
