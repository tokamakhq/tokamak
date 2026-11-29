package usagejournal

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"tokamak/core/internal/domain/usagetracking"
)

func TestRestartRetainsEvidenceAndPoisonDoesNotStarve(t *testing.T) {
	dir := t.TempDir()
	j, err := New(dir)
	require.NoError(t, err)
	at := time.Now().UTC()
	id := usagetracking.NewExecutionID()
	for _, model := range []string{"poison", "valid"} {
		require.NoError(t, j.Put(usagetracking.UsageEvent{ExecutionID: id, Model: model, CreatedAt: at, InputTokens: 100}))
	}
	j, err = New(dir)
	require.NoError(t, err)
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		entries, err := j.Pending(1)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		e := entries[0]
		seen[e.Event.Model] = true
		require.True(t, at.Equal(e.Event.CreatedAt))
		require.Equal(t, id, e.Event.ExecutionID)
		if e.Event.Model == "valid" {
			require.NoError(t, j.Ack(e.ID))
		}
	}
	require.Len(t, seen, 2)
	entries, err := j.Pending(10)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "poison", entries[0].Event.Model)
}

func TestNewChecksWritableMountAndLeavesNoProbe(t *testing.T) {
	dir := t.TempDir()
	_, err := New(dir)
	require.NoError(t, err)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	path := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(path, []byte("file"), 0600))
	_, err = New(path)
	require.Error(t, err)
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce Unix directory modes")
	}
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if probe, err := os.CreateTemp(dir, "privilege-check"); err == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("privileged process bypasses directory permissions")
	}
	_, err = New(dir)
	require.ErrorContains(t, err, "not writable")
}
