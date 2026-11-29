package migrationtest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/infra/database/repository/capturerepo"
)

// anthropicTurn builds one request of a growing Claude-style conversation and
// its streamed-then-folded response.
func anthropicTurn(id, session string, at time.Time, history []string, reply, toolID string) capture.Event {
	settings := capture.DefaultSettings(9)
	settings.Mode = capture.ModeFull
	// history entries are raw JSON messages or plain user text.
	var msgs []string
	for _, h := range history {
		if strings.HasPrefix(h, "{") {
			msgs = append(msgs, h)
			continue
		}
		msgs = append(msgs, fmt.Sprintf(`{"role":"user","content":%q}`, h))
	}
	req := `{"model":"claude-opus-5-5","system":[{"type":"text","text":"You control a robot arm."}],` +
		`"tools":[{"name":"move","description":"move the arm","input_schema":{"type":"object"}}],"messages":[` + strings.Join(msgs, ",") + `]}`
	content := fmt.Sprintf(`[{"type":"thinking","thinking":"plan"},{"type":"text","text":%q}`, reply)
	if toolID != "" {
		content += fmt.Sprintf(`,{"type":"tool_use","id":%q,"name":"move","input":{"x":1}}`, toolID)
	}
	content += "]"
	resp := `{"type":"message","role":"assistant","stop_reason":"end_turn","content":` + content + `}`
	return capture.Event{ExecutionID: id, OrganizationID: 9, UserID: "42", Route: "/v1/messages", ClientSessionID: session,
		ClientName: "claude-code", ModelRequested: "claude-opus-5-5", Request: []byte(req), Response: []byte(resp),
		Status: 200, PromptTokens: 100, CompletionTokens: 20, Tags: []string{"task:pick-and-place"},
		StartedAt: at.Add(-time.Second), EndedAt: at,
		Decision: capture.Decision{Capture: true, Mode: capture.ModeFull, Settings: settings, Destination: capture.DestinationPlatform}}
}

func gunzipAll(t *testing.T, b []byte) []byte {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	return out
}

// the schema: sessions fold from records, browse/search pages, labels land on the
// session, and every export format writes its parts, card and manifest last.
func Test000128_CaptureSessionsBrowseAndExport(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion) // the repository writes the member self-export and capture columns; 128's shapes are asserted below
	require.True(t, h.HasTable(t, "capture_sessions"))
	require.True(t, h.HasTable(t, "capture_exports"))
	require.True(t, h.HasColumn(t, "capture_records", "session_key"))
	_, err := h.DB.Exec(`INSERT INTO users (id, issuer, subject, email, name) VALUES (42, 't', 'u42', 'james@acme.test', 'James')`)
	require.NoError(t, err)

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := capturerepo.New(gdb)
	ctx := context.Background()
	platform := newMemStore("tokamak-capture")
	svc := capture.NewService(capture.Config{Enabled: true}, repo, featuresOn{}, memFactory{platform: platform, org: platform}, plainCipher{}, zerolog.Nop())
	up := capture.NewUploader(svc, zerolog.Nop())

	now := time.Now().UTC().Truncate(time.Second)
	turns := []capture.Event{
		anthropicTurn("aaaaaaaa-0000-4000-8000-000000000001", "sess-A", now.Add(-3*time.Minute), []string{"pick the red cube"}, "Moving to the cube.", "toolu_1"),
		anthropicTurn("aaaaaaaa-0000-4000-8000-000000000002", "sess-A", now.Add(-2*time.Minute), []string{"pick the red cube",
			`{"role":"assistant","content":[{"type":"text","text":"Moving to the cube."},{"type":"tool_use","id":"toolu_1","name":"move","input":{"x":1}}]}`,
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"arrived"},{"type":"text","text":"done moving, now grasp"}]}`}, "Grasped the gripper firmly.", ""),
		anthropicTurn("bbbbbbbb-0000-4000-8000-000000000001", "sess-B", now.Add(-time.Minute), []string{"calibrate the camera"}, "Calibrated.", ""),
	}
	for _, ev := range turns {
		b, err := capture.Build(ev, "captures", "tokamak-capture")
		require.NoError(t, err)
		require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b}))
	}
	for up.Pass(ctx) > 0 {
	}
	require.EqualValues(t, 3, h.QueryInt(t, `SELECT count(*) FROM capture_records`))

	// Sessions fold, and the manifest job writes one manifest per session.
	man := capture.NewManifester(svc, time.Hour, zerolog.Nop())
	folded, written := man.Pass(ctx)
	require.EqualValues(t, 2, folded)
	require.Equal(t, 2, written)
	require.Len(t, platform.keys("/sessions/"), 2)
	_, written = man.Pass(ctx)
	require.Equal(t, 0, written, "an unchanged session is not rewritten")

	// Browse: filters, search, paging.
	rows, next, sum, err := svc.List(ctx, 9, capture.Filter{Limit: 2})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NotEmpty(t, next)
	require.EqualValues(t, 3, sum.Records)
	require.EqualValues(t, 2, sum.Sessions)
	require.Equal(t, "james@acme.test", rows[0].UserEmail)
	rest, next2, _, err := svc.List(ctx, 9, capture.Filter{Limit: 2, Cursor: next})
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.Empty(t, next2)
	hits, _, _, err := svc.List(ctx, 9, capture.Filter{Query: "gripp"})
	require.NoError(t, err)
	require.Len(t, hits, 1, "prefix search over the preview")
	tagged, _, _, err := svc.List(ctx, 9, capture.Filter{Tags: []string{"task:pick-and-place"}, Session: "sess-A"})
	require.NoError(t, err)
	require.Len(t, tagged, 2)

	facets, err := svc.Facets(ctx, 9, time.Time{}, time.Time{})
	require.NoError(t, err)
	require.Equal(t, []string{"claude-opus-5-5"}, facets.Models)
	require.Equal(t, []string{"task:pick-and-place"}, facets.Tags)
	require.Equal(t, "james@acme.test", facets.Users[0].Email)

	// Detail rehydrates the request from its blocks.
	d, err := svc.Record(ctx, 9, turns[1].ExecutionID, time.Minute)
	require.NoError(t, err)
	body := d.Envelope["request"].(map[string]any)["body"].(map[string]any)
	require.Len(t, body["messages"], 3)
	require.Equal(t, "You control a robot arm.", body["system"].([]any)[0].(map[string]any)["text"])
	require.NotEmpty(t, d.RawURL)

	// Sessions and labels.
	sessions, _, err := svc.Sessions(ctx, 9, capture.Filter{})
	require.NoError(t, err)
	require.Len(t, sessions, 2)
	yes, reward, src := true, 0.9, "tests"
	row, err := svc.SetLabels(ctx, 9, "sess-A", capture.Labels{Labels: []string{"outcome:success"}, Resolved: &yes, Reward: &reward, LabelSource: &src}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"outcome:success"}, row.Labels)
	require.True(t, *row.Resolved)
	bad := 2.0
	_, err = svc.SetLabels(ctx, 9, "sess-A", capture.Labels{Reward: &bad}, nil)
	require.ErrorIs(t, err, capture.ErrInvalid)
	detail, err := svc.Session(ctx, 9, "sess-A")
	require.NoError(t, err)
	require.Len(t, detail.Records, 2)
	require.Equal(t, 2, detail.Session.RecordCount)
	_, written = man.Pass(ctx)
	require.Equal(t, 1, written, "a labelled session's manifest is rewritten")

	// Exports: every format, resolved_only keeps sess-A only.
	x := capture.NewExporter(svc, time.Hour, zerolog.Nop())
	for _, format := range []string{capture.FormatATIF, capture.FormatTRL, capture.FormatShareGPT, capture.FormatNative, capture.FormatLeRobot} {
		e, err := svc.CreateExport(ctx, 9, capture.ExportRequest{Format: format, Filters: capture.ExportFilters{ResolvedOnly: true}, Annotations: true}, nil)
		require.NoError(t, err, format)
		require.True(t, x.RunOnce(ctx), format)
		got, err := svc.ExportWithLinks(ctx, 9, e.ID, time.Minute)
		require.NoError(t, err)
		require.Equal(t, "done", got.State, "%s: %v", format, got.Error)
		require.Equal(t, 1, got.Sessions, format)
		require.Equal(t, 2, got.Steps, format)
		require.Equal(t, "manifest.json", got.Files[len(got.Files)-1].Name, "the manifest is written last")
		require.NotEmpty(t, got.Files[0].URL)
		card, err := platform.Get(ctx, got.ObjectPrefix+"/README.md")
		require.NoError(t, err)
		require.Contains(t, string(card), "Personal and Sensitive Information")

		switch format {
		case capture.FormatATIF:
			raw, _ := platform.Get(ctx, got.ObjectPrefix+"/data/part-00000.jsonl.gz")
			var tr map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(gunzipAll(t, raw)), &tr))
			require.Equal(t, "ATIF-v1.8", tr["schema_version"])
			steps := tr["steps"].([]any)
			require.Equal(t, "system", steps[0].(map[string]any)["source"], "the system prompt is a step")
			require.NotEmpty(t, tr["agent"].(map[string]any)["tool_definitions"])
			var agents, users int
			for _, s := range steps {
				switch s.(map[string]any)["source"] {
				case "agent":
					agents++
				case "user":
					users++
				}
			}
			require.Equal(t, 2, agents)
			require.Equal(t, 2, users, "the repeated first turn is not emitted twice")
			obs := steps[2].(map[string]any)["observation"].(map[string]any)["results"].([]any)
			require.Equal(t, "toolu_1", obs[0].(map[string]any)["source_call_id"], "the tool result is the first agent step's observation")
			meta := tr["extra"].(map[string]any)["_tokamak"].(map[string]any)
			require.Equal(t, true, meta["resolved"])
		case capture.FormatTRL:
			raw, _ := platform.Get(ctx, got.ObjectPrefix+"/data/part-00000.jsonl.gz")
			var line struct {
				Messages []capture.Message `json:"messages"`
				Tools    string            `json:"tools"`
			}
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(gunzipAll(t, raw)), &line))
			require.Equal(t, "system", line.Messages[0].Role)
			require.Equal(t, "assistant", line.Messages[len(line.Messages)-1].Role)
			require.True(t, *line.Messages[len(line.Messages)-1].Loss)
			require.Contains(t, line.Tools, `"parameters"`, "tools are a JSON string in OpenAI shape")
			var calls int
			for _, m := range line.Messages {
				calls += len(m.ToolCalls)
			}
			require.Equal(t, 1, calls)
		case capture.FormatLeRobot:
			data, err := platform.Get(ctx, got.ObjectPrefix+"/data/chunk-000/file-000.parquet")
			require.NoError(t, err)
			f, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)))
			require.NoError(t, err)
			require.EqualValues(t, 2, f.NumRows())
			for _, col := range []string{"episode_index", "frame_index", "index", "timestamp", "task_index", "messages"} {
				_, ok := f.Schema().Lookup(col)
				require.True(t, ok, col)
			}
			_, err = platform.Get(ctx, got.ObjectPrefix+"/meta/info.json")
			require.NoError(t, err)
		}
	}
	exports, err := svc.Exports(ctx, 9)
	require.NoError(t, err)
	require.Len(t, exports, 5)

}
