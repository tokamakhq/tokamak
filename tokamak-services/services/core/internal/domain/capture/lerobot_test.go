package capture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

type lerobotSink struct {
	names []string
	files map[string][]byte
}

func (s *lerobotSink) put(name string, body []byte, _ string) error {
	if s.files == nil {
		s.files = map[string][]byte{}
	}
	s.names = append(s.names, name)
	s.files[name] = append([]byte(nil), body...)
	return nil
}

func readParquet[T any](t *testing.T, body []byte) []T {
	t.Helper()
	r := parquet.NewGenericReader[T](bytes.NewReader(body))
	defer r.Close()
	out := make([]T, r.NumRows())
	n, err := r.Read(out)
	if err != nil && !errors.Is(err, io.EOF) {
		require.NoError(t, err)
	}
	return out[:n]
}

func lerobotTrajectory(key string, steps int, resolved bool) Trajectory {
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	tr := Trajectory{Session: SessionRow{SessionKey: key, FirstAt: start, Tags: []string{"task:" + key[:1]}, Resolved: &resolved}}
	for i := 0; i < steps; i++ {
		tr.Steps = append(tr.Steps, Step{ExecutionID: fmt.Sprintf("%s-%d", key, i), Model: "m",
			Timestamp: start.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
			NewInput:  []Message{{Role: "user", Content: strings.Repeat("x", 300)}},
			Response:  &Message{Role: "assistant", Content: "ok"}})
	}
	return tr
}

// Frames stream into data files that roll between episodes, never inside
// one; every episode row names the file holding it and its frame range, and
// info.json totals agree with what was written.
func TestLeRobotWriterStreamsAndRollsDataFiles(t *testing.T) {
	sink := &lerobotSink{}
	w := newLeRobotWriter(sink.put)
	w.fileBytes, w.rowGroupBytes, w.chunkSize = 2<<10, 512, 2

	lengths := []int{3, 1, 4, 2, 5, 1, 3}
	total := 0
	for i, n := range lengths {
		require.NoError(t, w.add(i, lerobotTrajectory(fmt.Sprintf("s%d", i), n, i%2 == 0), false))
		total += n
	}
	require.NoError(t, w.finish(&Export{ID: "cex_test"}))

	var dataFiles []string
	for _, n := range sink.names {
		if strings.HasPrefix(n, "data/") {
			dataFiles = append(dataFiles, n)
		}
	}
	require.Greater(t, len(dataFiles), 2, "a small file threshold rolls several data files")
	require.Equal(t, "data/chunk-000/file-000.parquet", dataFiles[0])
	require.Equal(t, "data/chunk-000/file-001.parquet", dataFiles[1])
	require.Equal(t, "data/chunk-001/file-000.parquet", dataFiles[2], "chunk directories hold chunks_size files")
	require.Equal(t, []string{"meta/episodes/chunk-000/file-000.parquet", "meta/tasks.parquet", "meta/info.json"},
		sink.names[len(dataFiles):], "metadata is written after every data file")

	frames := 0
	byFile := map[string][]lerobotFrame{}
	for _, name := range dataFiles {
		rows := readParquet[lerobotFrame](t, sink.files[name])
		byFile[name] = rows
		frames += len(rows)
	}
	require.Equal(t, total, frames)

	eps := readParquet[lerobotEpisode](t, sink.files["meta/episodes/chunk-000/file-000.parquet"])
	require.Len(t, eps, len(lengths))
	next := int64(0)
	for i, ep := range eps {
		require.EqualValues(t, i, ep.EpisodeIndex)
		require.EqualValues(t, lengths[i], ep.Length)
		require.Equal(t, next, ep.FromIndex)
		require.Equal(t, ep.FromIndex+ep.Length, ep.ToIndex)
		next = ep.ToIndex
		rows := byFile[fmt.Sprintf("data/chunk-%03d/file-%03d.parquet", ep.DataChunk, ep.DataFile)]
		var mine int
		for _, f := range rows {
			if f.EpisodeIndex == ep.EpisodeIndex {
				require.GreaterOrEqual(t, f.Index, ep.FromIndex)
				require.Less(t, f.Index, ep.ToIndex)
				mine++
			}
		}
		require.EqualValues(t, ep.Length, mine, "episode %d lives wholly in the file it names", i)
	}

	var info map[string]any
	require.NoError(t, json.Unmarshal(sink.files["meta/info.json"], &info))
	require.EqualValues(t, len(lengths), info["total_episodes"])
	require.EqualValues(t, total, info["total_frames"])
	require.EqualValues(t, 2, info["chunks_size"])
	require.EqualValues(t, (len(dataFiles)+1)/2, info["total_chunks"])
	require.EqualValues(t, 1, info["total_tasks"], "one task across every episode")
	require.EqualValues(t, len(dataFiles), info["tokamak"].(map[string]any)["data_files"])

	tasks := readParquet[lerobotTask](t, sink.files["meta/tasks.parquet"])
	require.Len(t, tasks, 1)
	require.Equal(t, "task:s", tasks[0].Task)
}

// An export that selected nothing still writes one (empty) data file.
func TestLeRobotWriterEmptyExport(t *testing.T) {
	sink := &lerobotSink{}
	w := newLeRobotWriter(sink.put)
	require.NoError(t, w.finish(&Export{ID: "cex_empty"}))
	require.Equal(t, "data/chunk-000/file-000.parquet", sink.names[0])
	f, err := parquet.OpenFile(bytes.NewReader(sink.files[sink.names[0]]), int64(len(sink.files[sink.names[0]])))
	require.NoError(t, err)
	require.EqualValues(t, 0, f.NumRows())
	var info map[string]any
	require.NoError(t, json.Unmarshal(sink.files["meta/info.json"], &info))
	require.EqualValues(t, 0, info["total_episodes"])
	require.EqualValues(t, 1, info["total_chunks"])
}

// With default thresholds a normal export stays in the one file the v3 layout
// names first, as the earlier single-buffer writer produced.
func TestLeRobotWriterDefaultLayout(t *testing.T) {
	sink := &lerobotSink{}
	w := newLeRobotWriter(sink.put)
	require.NoError(t, w.add(0, lerobotTrajectory("a1", 2, true), false))
	require.NoError(t, w.add(1, lerobotTrajectory("b1", 3, false), true))
	require.NoError(t, w.finish(&Export{ID: "cex_default"}))
	require.Equal(t, []string{"data/chunk-000/file-000.parquet", "meta/episodes/chunk-000/file-000.parquet", "meta/tasks.parquet", "meta/info.json"}, sink.names)
	rows := readParquet[lerobotFrame](t, sink.files["data/chunk-000/file-000.parquet"])
	require.Len(t, rows, 5)
	require.True(t, rows[1].NextDone)
	require.True(t, *rows[1].NextSuccess)
	require.Nil(t, rows[0].NextSuccess)
	require.EqualValues(t, 4, rows[4].Index)
}
