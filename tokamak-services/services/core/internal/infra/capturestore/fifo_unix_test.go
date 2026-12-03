//go:build !windows

package capturestore

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/capture"
)

func TestLocalStoreRefusesFIFOPromptly(t *testing.T) {
	s := newLocal(t)
	key := "captures/org=1/rec.json.gz"
	full := filepath.Join(s.Root(), filepath.FromSlash(key))
	require.NoError(t, s.Put(context.Background(), "captures/org=1/other.json.gz", []byte("x"), "", ""))
	require.NoError(t, syscall.Mkfifo(full, 0o600)) // no writer

	done := make(chan error, 1)
	go func() {
		_, err := s.Get(context.Background(), key)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, capture.ErrNotFound)
	case <-time.After(5 * time.Second):
		t.Fatal("Get blocked on a FIFO")
	}
}
