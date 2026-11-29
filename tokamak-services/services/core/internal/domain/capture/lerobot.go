package capture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/parquet-go/parquet-go"
)

// The LeRobot v3 view (docs §7): episode = session, frame = one request/
// response pair. Every frame carries LeRobot's index columns; messages are a
// JSON string column so Arrow sees one type across rows.
//
// Frames are STREAMED: each goes straight into a parquet.GenericWriter, row
// groups are flushed once their buffered text passes lerobotRowGroupBytes,
// and the data file is closed and uploaded once it passes lerobotFileBytes
// (never mid-episode: v3 keeps an episode inside one file). Frame data is
// bounded by one row group plus one data file, however many sessions an
// export has; the episode rows and the task list are small per session and
// are still held until finish, so they grow with the session count.
// Files land at data/chunk-{chunk_index:03d}/file-{file_index:03d}.parquet,
// lerobotChunkSize files per chunk directory, and every episode row records
// the file that holds it (data/chunk_index, data/file_index) and its global
// frame range (dataset_from_index, dataset_to_index).

const (
	lerobotChunkSize     = 1000     // data files per chunk directory (info.json chunks_size)
	lerobotFileBytes     = 64 << 20 // roll the data file once it passes this (data_files_size_in_mb)
	lerobotRowGroupBytes = 8 << 20  // flush a row group once its buffered frame text passes this
)

type lerobotFrame struct {
	EpisodeIndex     int64   `parquet:"episode_index"`
	FrameIndex       int64   `parquet:"frame_index"`
	Index            int64   `parquet:"index"`
	Timestamp        float32 `parquet:"timestamp"`
	TaskIndex        int64   `parquet:"task_index"`
	ExecutionID      string  `parquet:"execution_id"`
	Model            string  `parquet:"model"`
	Messages         string  `parquet:"messages"`
	Response         string  `parquet:"response"`
	PromptTokens     int64   `parquet:"prompt_tokens"`
	CompletionTokens int64   `parquet:"completion_tokens"`
	NextSuccess      *bool   `parquet:"next.success,optional"`
	NextDone         bool    `parquet:"next.done"`
}

type lerobotEpisode struct {
	EpisodeIndex int64    `parquet:"episode_index"`
	Tasks        []string `parquet:"tasks,list"`
	Length       int64    `parquet:"length"`
	DataChunk    int64    `parquet:"data/chunk_index"`
	DataFile     int64    `parquet:"data/file_index"`
	FromIndex    int64    `parquet:"dataset_from_index"`
	ToIndex      int64    `parquet:"dataset_to_index"`
	SessionKey   string   `parquet:"session_key"`
	Client       string   `parquet:"client"`
	Tags         []string `parquet:"tags,list"`
	Labels       []string `parquet:"labels,list"`
	Resolved     *bool    `parquet:"resolved,optional"`
	Reward       *float64 `parquet:"reward,optional"`
	OutcomeSrc   string   `parquet:"outcome_source"`
}

type lerobotTask struct {
	TaskIndex int64  `parquet:"task_index"`
	Task      string `parquet:"task"`
}

// lerobotPut uploads one finished file of the dataset.
type lerobotPut func(name string, body []byte, contentType string) error

const parquetContentType = "application/vnd.apache.parquet"

type lerobotWriter struct {
	put lerobotPut
	// thresholds (the constants above; smaller in tests)
	fileBytes, rowGroupBytes, chunkSize int

	dataBuf   bytes.Buffer
	data      *parquet.GenericWriter[lerobotFrame]
	fileIndex int // the data file being written (global, across chunks)
	fileRows  int64
	pending   int // frame text buffered in the open row group

	epBuf    bytes.Buffer
	eps      *parquet.GenericWriter[lerobotEpisode]
	episodes int

	tasks    map[string]int64
	taskList []lerobotTask
	index    int64
}

func newLeRobotWriter(put lerobotPut) *lerobotWriter {
	w := &lerobotWriter{put: put, fileBytes: lerobotFileBytes, rowGroupBytes: lerobotRowGroupBytes,
		chunkSize: lerobotChunkSize, tasks: map[string]int64{}}
	// No bufio stage: the output is already memory, and an unbuffered writer
	// keeps dataBuf.Len() an exact measure of the flushed file.
	w.data = parquet.NewGenericWriter[lerobotFrame](&w.dataBuf, parquet.WriteBufferSize(0))
	w.eps = parquet.NewGenericWriter[lerobotEpisode](&w.epBuf, parquet.WriteBufferSize(0))
	return w
}

func (w *lerobotWriter) taskIndex(task string) int64 {
	if i, ok := w.tasks[task]; ok {
		return i
	}
	i := int64(len(w.taskList))
	w.tasks[task] = i
	w.taskList = append(w.taskList, lerobotTask{TaskIndex: i, Task: task})
	return i
}

func (w *lerobotWriter) dataName(fileIndex int) string {
	return fmt.Sprintf("data/chunk-%03d/file-%03d.parquet", fileIndex/w.chunkSize, fileIndex%w.chunkSize)
}

func (w *lerobotWriter) add(episode int, tr Trajectory, stripSystem bool) error {
	task := taskOf(tr.Session)
	if task == "" {
		task = tr.Session.Title
	}
	if task == "" {
		task = "untitled"
	}
	ti := w.taskIndex(task)
	start := tr.Session.FirstAt
	from := w.index
	for i, s := range tr.Steps {
		in := s.NewInput
		if i == 0 && s.System != "" && !stripSystem {
			in = append([]Message{{Role: "system", Content: s.System}}, in...)
		}
		msgs, _ := json.Marshal(in)
		resp, _ := json.Marshal(s.Response)
		ts := float32(0)
		if t, err := time.Parse(time.RFC3339Nano, s.Timestamp); err == nil && !start.IsZero() {
			ts = float32(t.Sub(start).Seconds())
		}
		f := lerobotFrame{EpisodeIndex: int64(episode), FrameIndex: int64(i), Index: w.index, Timestamp: ts, TaskIndex: ti,
			ExecutionID: s.ExecutionID, Model: s.Model, Messages: string(msgs), Response: string(resp),
			PromptTokens: int64(s.PromptTokens), CompletionTokens: int64(s.CompletionTokens), NextDone: i == len(tr.Steps)-1}
		if f.NextDone {
			f.NextSuccess = tr.Session.Resolved
		}
		if _, err := w.data.Write([]lerobotFrame{f}); err != nil {
			return fmt.Errorf("lerobot data: %w", err)
		}
		w.index++
		w.fileRows++
		w.pending += len(msgs) + len(resp) + len(s.ExecutionID) + len(s.Model) + 64
		if w.pending >= w.rowGroupBytes {
			if err := w.data.Flush(); err != nil {
				return fmt.Errorf("lerobot data: %w", err)
			}
			w.pending = 0
		}
	}
	src := ""
	if tr.Session.LabelSource != nil {
		src = *tr.Session.LabelSource
	}
	ep := lerobotEpisode{EpisodeIndex: int64(episode), Tasks: []string{task}, Length: int64(len(tr.Steps)),
		DataChunk: int64(w.fileIndex / w.chunkSize), DataFile: int64(w.fileIndex % w.chunkSize), FromIndex: from, ToIndex: w.index,
		SessionKey: tr.Session.SessionKey, Client: tr.Session.ClientName, Tags: nonNilTags(tr.Session.Tags),
		Labels: nonNilTags(tr.Session.Labels), Resolved: tr.Session.Resolved, Reward: tr.Session.Reward, OutcomeSrc: src}
	if _, err := w.eps.Write([]lerobotEpisode{ep}); err != nil {
		return fmt.Errorf("lerobot episodes: %w", err)
	}
	w.episodes++
	// Roll between episodes only: an episode never spans two files.
	if w.dataBuf.Len()+w.pending >= w.fileBytes {
		return w.rollData()
	}
	return nil
}

// rollData closes the open data file, uploads it and starts the next one.
func (w *lerobotWriter) rollData() error {
	if err := w.data.Close(); err != nil {
		return fmt.Errorf("lerobot data: %w", err)
	}
	if err := w.put(w.dataName(w.fileIndex), w.dataBuf.Bytes(), parquetContentType); err != nil {
		return err
	}
	w.fileIndex++
	w.fileRows, w.pending = 0, 0
	w.dataBuf.Reset()
	w.data.Reset(&w.dataBuf)
	return nil
}

// finish uploads the last data file (an empty one if the export selected
// nothing, so the dataset always has one), then the metadata.
func (w *lerobotWriter) finish(e *Export) error {
	if w.fileRows > 0 || w.fileIndex == 0 {
		if err := w.rollData(); err != nil {
			return err
		}
	}
	files := w.fileIndex
	if err := w.eps.Close(); err != nil {
		return fmt.Errorf("lerobot episodes: %w", err)
	}
	if err := w.put("meta/episodes/chunk-000/file-000.parquet", w.epBuf.Bytes(), parquetContentType); err != nil {
		return err
	}
	var tasks bytes.Buffer
	if err := parquet.Write(&tasks, w.taskList); err != nil {
		return fmt.Errorf("lerobot tasks: %w", err)
	}
	if err := w.put("meta/tasks.parquet", tasks.Bytes(), parquetContentType); err != nil {
		return err
	}
	info := map[string]any{
		"codebase_version": "v3.0", "robot_type": "tokamak-agent", "total_episodes": w.episodes,
		"total_frames": w.index, "total_tasks": len(w.taskList), "chunks_size": w.chunkSize,
		"total_chunks": (files + w.chunkSize - 1) / w.chunkSize, "data_files_size_in_mb": w.fileBytes >> 20, "fps": nil,
		"data_path": "data/chunk-{chunk_index:03d}/file-{file_index:03d}.parquet",
		"features": map[string]any{
			"episode_index": map[string]any{"dtype": "int64", "shape": []int{1}},
			"frame_index":   map[string]any{"dtype": "int64", "shape": []int{1}},
			"index":         map[string]any{"dtype": "int64", "shape": []int{1}},
			"timestamp":     map[string]any{"dtype": "float32", "shape": []int{1}},
			"task_index":    map[string]any{"dtype": "int64", "shape": []int{1}},
			"messages":      map[string]any{"dtype": "string", "shape": []int{1}, "info": "JSON: this step's new inputs (OpenAI chat messages)"},
			"response":      map[string]any{"dtype": "string", "shape": []int{1}, "info": "JSON: the assistant message"},
			"next.success":  map[string]any{"dtype": "bool", "shape": []int{1}},
			"next.done":     map[string]any{"dtype": "bool", "shape": []int{1}},
		},
		"tokamak": map[string]any{"export_id": e.ID, "envelope_version": EnvelopeVersion, "data_files": files},
	}
	infoJSON, _ := json.MarshalIndent(info, "", "  ")
	return w.put("meta/info.json", infoJSON, "application/json")
}
