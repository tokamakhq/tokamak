package models

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeRefreshCoalescesAndCachesFailures(t *testing.T) {
	var s nativeRefreshState
	var calls atomic.Int32
	failed := errors.New("unavailable")
	refresh := func(context.Context) error { calls.Add(1); return failed }
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); require.ErrorIs(t, s.run(context.Background(), refresh), failed) }()
	}
	wg.Wait()
	require.EqualValues(t, 1, calls.Load())
	s.mu.Lock()
	s.next = time.Time{}
	s.mu.Unlock()
	require.ErrorIs(t, s.run(context.Background(), refresh), failed)
	require.EqualValues(t, 2, calls.Load())
}

func TestNativeRefreshCallerCancellationDoesNotCancelSharedWork(t *testing.T) {
	var s nativeRefreshState
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() {
		errs <- s.run(ctx, func(work context.Context) error {
			close(started)
			<-release
			defer close(finished)
			return work.Err()
		})
	}()
	<-started
	cancel()
	require.ErrorIs(t, <-errs, context.Canceled)
	close(release)
	<-finished
	require.NoError(t, s.run(context.Background(), func(context.Context) error { t.Error("unexpected second refresh"); return nil }))
}
