package migrationtest

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/infra/database/repository/capturerepo"
)

// the schema: a member exports only the requests they sent. A session two people
// wrote to (one client session id, so one session key) is exported to each
// with their own steps only, and the second writer finds it although the
// folded session names the first. The switch, the per-member cap, the
// subject column and the read isolation are checked against Postgres.
func Test000140_MemberSelfExportIsLimitedToTheMembersOwnRecords(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	require.True(t, h.HasColumn(t, "org_capture_settings", "member_self_export"))
	require.True(t, h.HasColumn(t, "capture_exports", "scope"))
	require.True(t, h.HasColumn(t, "capture_exports", "subject_user_id"))
	for _, q := range []string{
		`INSERT INTO users (id, issuer, subject, email, name) VALUES (42, 't', 'u42', 'james@acme.test', 'James')`,
		`INSERT INTO users (id, issuer, subject, email, name) VALUES (43, 't', 'u43', 'mai@acme.test', 'Mai')`,
		`INSERT INTO users (id, issuer, subject, email, name) VALUES (44, 't', 'u44', 'outsider@acme.test', 'Out')`,
		`INSERT INTO organizations (id, public_id, name, slug) VALUES (9, 'org_acme', 'Acme', 'acme')`,
		`INSERT INTO organization_members (public_id, organization_id, user_id, role) VALUES ('om_42', 9, 42, 'member')`,
		`INSERT INTO organization_members (public_id, organization_id, user_id, role) VALUES ('om_43', 9, 43, 'owner')`,
	} {
		_, err := h.DB.Exec(q)
		require.NoError(t, err, q)
	}
	// The constraint ties the subject to the scope.
	_, err := h.DB.Exec(`INSERT INTO capture_exports (id, organization_id, format, request, scope) VALUES ('cex_bad', 9, 'atif', '{}', 'self')`)
	require.Error(t, err, "a self export without a subject is refused")
	_, err = h.DB.Exec(`INSERT INTO capture_exports (id, organization_id, format, request, scope, subject_user_id) VALUES ('cex_bad2', 9, 'atif', '{}', 'org', '42')`)
	require.Error(t, err, "an organization export never names a subject")

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := capturerepo.New(gdb)
	ctx := context.Background()
	bucket := newMemStore("tokamak-capture")
	// One upload worker: parallel uploads of one session's records can deadlock
	// in Postgres and be retried later, which a single drain loop would miss.
	svc := capture.NewService(capture.Config{Enabled: true, UploadWorkers: 1}, repo, featuresOn{}, storeFactory{bucket}, plainCipher{}, zerolog.Nop())

	now := time.Now().UTC().Truncate(time.Second)
	mai := func(ev capture.Event) capture.Event { ev.UserID = "43"; return ev }
	turns := []capture.Event{
		// sess-shared: Mai (43) writes first, James (42) second.
		mai(anthropicTurn("dddddddd-0000-4000-8000-000000000001", "sess-shared", now.Add(-5*time.Minute), []string{"mai's secret plan"}, "Noted.", "")),
		anthropicTurn("dddddddd-0000-4000-8000-000000000002", "sess-shared", now.Add(-4*time.Minute), []string{"james asks about cubes"}, "Cubes.", ""),
		// sess-james: James alone.
		anthropicTurn("dddddddd-0000-4000-8000-000000000003", "sess-james", now.Add(-3*time.Minute), []string{"pick the red cube"}, "Done.", ""),
		// sess-mai: Mai alone.
		mai(anthropicTurn("dddddddd-0000-4000-8000-000000000004", "sess-mai", now.Add(-2*time.Minute), []string{"only mai"}, "Ok.", "")),
	}
	up := capture.NewUploader(svc, zerolog.Nop())
	for _, ev := range turns {
		b, err := capture.Build(ev, "captures", "tokamak-capture")
		require.NoError(t, err)
		require.NoError(t, repo.InsertOutbox(ctx, []capture.Built{b}))
	}
	for up.Pass(ctx) > 0 {
	}
	man := capture.NewManifester(svc, time.Hour, zerolog.Nop())
	_, _ = man.Pass(ctx)
	require.Equal(t, "43", h.QueryStr(t, `SELECT user_id FROM capture_sessions WHERE session_key = 'sess-shared'`),
		"the folded session names its first writer")

	window := capture.ExportRequest{From: now.Add(-time.Hour), To: now.Add(time.Minute), Format: capture.FormatATIF}

	// Off by default: the summary says so and an export is refused.
	sum, err := svc.SelfSummary(ctx, 9, 42, window.From, window.To)
	require.NoError(t, err)
	require.False(t, sum.MemberExport)
	require.False(t, sum.CanExport)
	_, err = svc.CreateSelfExport(ctx, 9, 42, window)
	require.ErrorIs(t, err, capture.ErrSelfExportDisabled)

	st := capture.DefaultSettings(9)
	st.Mode, st.MemberSelfExport = capture.ModeFull, true
	_, err = svc.UpdateSettings(ctx, st)
	require.NoError(t, err)
	got, _, err := svc.Settings(ctx, 9)
	require.NoError(t, err)
	require.True(t, got.MemberSelfExport, "the switch round-trips")

	// A non-member is refused even with the switch on.
	_, err = svc.SelfSummary(ctx, 9, 44, window.From, window.To)
	require.ErrorIs(t, err, capture.ErrNotMember)
	_, err = svc.CreateSelfExport(ctx, 9, 44, window)
	require.ErrorIs(t, err, capture.ErrNotMember)

	sum, err = svc.SelfSummary(ctx, 9, 42, window.From, window.To)
	require.NoError(t, err)
	require.True(t, sum.CanExport)
	require.EqualValues(t, 2, sum.Counts.Records)
	require.EqualValues(t, 2, sum.Counts.Sessions)

	// The preview counts James's sessions (the shared one included) and only
	// his steps in them.
	p, err := svc.PreviewSelfExport(ctx, 9, 42, window)
	require.NoError(t, err)
	require.Equal(t, 2, p.Sessions)
	require.Equal(t, 2, p.Steps)

	// Naming anyone else, or asking for annotations, is refused.
	other := window
	other.UserIDs = []string{"43"}
	_, err = svc.CreateSelfExport(ctx, 9, 42, other)
	require.ErrorIs(t, err, capture.ErrInvalid)
	ann := window
	ann.Annotations = true
	_, err = svc.CreateSelfExport(ctx, 9, 42, ann)
	require.ErrorIs(t, err, capture.ErrInvalid)
	// session_keys may only name sessions the member wrote to; the shared
	// one counts, Mai's own does not.
	shared := window
	shared.SessionKeys = []string{"sess-shared"}
	p, err = svc.PreviewSelfExport(ctx, 9, 42, shared)
	require.NoError(t, err)
	require.Equal(t, 1, p.Sessions)
	foreign := window
	foreign.SessionKeys = []string{"sess-shared", "sess-mai"}
	_, err = svc.PreviewSelfExport(ctx, 9, 42, foreign)
	require.ErrorIs(t, err, capture.ErrInvalid)
	_, err = svc.CreateSelfExport(ctx, 9, 42, foreign)
	require.ErrorIs(t, err, capture.ErrInvalid)

	// Tags are judged on the member's own records: Mai's tag on the shared
	// session (which the folded session carries) selects it for Mai, never
	// for James, so his preview cannot reveal it.
	_, err = h.DB.Exec(`UPDATE capture_records SET tags = '{task:secret}' WHERE organization_id = 9 AND session_key = 'sess-shared' AND user_id = '43'`)
	require.NoError(t, err)
	_, err = h.DB.Exec(`UPDATE capture_sessions SET tags = '{task:secret}' WHERE organization_id = 9 AND session_key = 'sess-shared'`)
	require.NoError(t, err)
	tagged := window
	tagged.Tags = []string{"task:secret"}
	p, err = svc.PreviewSelfExport(ctx, 9, 42, tagged)
	require.NoError(t, err)
	require.Equal(t, 0, p.Sessions, "another member's tag never selects a session for James")
	p, err = svc.PreviewSelfExport(ctx, 9, 43, tagged)
	require.NoError(t, err)
	require.Equal(t, 1, p.Sessions)
	require.Equal(t, 1, p.Steps)

	// The window is judged on the member's own records: James continuing the
	// shared session after Mai's turn does not pull it into a window that
	// holds none of hers.
	late := window
	late.From = now.Add(-4*time.Minute - 30*time.Second)
	p, err = svc.PreviewSelfExport(ctx, 9, 43, late)
	require.NoError(t, err)
	require.Equal(t, 1, p.Sessions, "only sess-mai has a record of Mai's in the window")
	require.Equal(t, 1, p.Steps)

	// An administrator's judgement of the shared session covers Mai's steps
	// too, so it does not travel with James's trajectory of it.
	resolved, reward, src := true, 0.9, "user"
	_, err = svc.SetLabels(ctx, 9, "sess-shared", capture.Labels{Labels: []string{"success"}, Resolved: &resolved, Reward: &reward, LabelSource: &src}, nil)
	require.NoError(t, err)
	_, err = svc.SetLabels(ctx, 9, "sess-james", capture.Labels{Resolved: &resolved, LabelSource: &src}, nil)
	require.NoError(t, err)
	// The preview matches what the export writes: the shared session counts
	// as unlabelled and is not "resolved" for James.
	p, err = svc.PreviewSelfExport(ctx, 9, 42, window)
	require.NoError(t, err)
	require.Equal(t, 2, p.Sessions)
	require.Equal(t, 1, p.Labelled)
	resolvedOnly := window
	resolvedOnly.Filters.ResolvedOnly = true
	p, err = svc.PreviewSelfExport(ctx, 9, 42, resolvedOnly)
	require.NoError(t, err)
	require.Equal(t, 1, p.Sessions, "only sess-james, wholly James's, is resolved for him")
	require.Equal(t, 1, p.Steps)

	e, err := svc.CreateSelfExport(ctx, 9, 42, window)
	require.NoError(t, err)
	require.Equal(t, capture.ExportScopeSelf, e.Scope)
	_, err = svc.CreateSelfExport(ctx, 9, 42, window)
	require.ErrorIs(t, err, capture.ErrExportInProgress, "one queued or running export per member")
	require.Equal(t, "42", h.QueryStr(t, `SELECT subject_user_id FROM capture_exports WHERE id = '`+e.ID+`'`))
	// A worker from before that schema change reads only the request JSON, which names a
	// user that does not exist: such a worker selects nothing instead of
	// running the member's export across the organization.
	var stored capture.ExportRequest
	require.NoError(t, json.Unmarshal([]byte(h.QueryStr(t, `SELECT request::text FROM capture_exports WHERE id = '`+e.ID+`'`)), &stored))
	require.Equal(t, []string{"member-self-export"}, stored.UserIDs)
	stored.SubjectUserID = ""
	oldWorker, err := repo.ExportSessions(ctx, 9, stored, 100)
	require.NoError(t, err)
	require.Empty(t, oldWorker)
	loaded, err := svc.SelfExportWithLinks(ctx, 9, 42, e.ID, time.Minute)
	require.NoError(t, err)
	require.Empty(t, loaded.Request.UserIDs, "the guard value never reaches a caller")

	x := capture.NewExporter(svc, time.Hour, zerolog.Nop())
	require.True(t, x.RunOnce(ctx))
	done, err := svc.SelfExportWithLinks(ctx, 9, 42, e.ID, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "done", done.State, "%v", done.Error)
	require.Equal(t, 2, done.Sessions)
	require.Equal(t, 2, done.Steps)

	raw, err := bucket.Get(ctx, done.ObjectPrefix+"/data/part-00000.jsonl.gz")
	require.NoError(t, err)
	data := string(gunzipAll(t, raw))
	require.Contains(t, data, "james asks about cubes")
	require.Contains(t, data, "pick the red cube")
	require.NotContains(t, data, "mai's secret plan", "another member's step in a shared session is never written")
	require.NotContains(t, data, "only mai")
	sawShared := false
	for _, line := range bytes.Split(bytes.TrimSpace([]byte(data)), []byte("\n")) {
		var tr map[string]any
		require.NoError(t, json.Unmarshal(line, &tr))
		meta := tr["extra"].(map[string]any)["_tokamak"].(map[string]any)
		require.Equal(t, "42", meta["user_id"])
		if meta["session_key"] == "sess-shared" {
			sawShared = true
			require.Empty(t, meta["labels"], "a shared session's labels are not the member's")
			require.Nil(t, meta["reward"])
			require.Nil(t, meta["resolved"])
			require.Nil(t, meta["label_source"])
		}
	}
	require.True(t, sawShared)
	var manifest map[string]any
	mb, err := bucket.Get(ctx, done.ObjectPrefix+"/manifest.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(mb, &manifest))
	require.Equal(t, "self", manifest["scope"])
	require.Equal(t, "42", manifest["subject_user_id"])

	// The export is James's alone: Mai cannot read or list it, and the
	// organization's list shows it with its scope and requester.
	_, err = svc.SelfExportWithLinks(ctx, 9, 43, e.ID, time.Minute)
	require.ErrorIs(t, err, capture.ErrNotFound)
	maiList, err := svc.SelfExports(ctx, 9, 43)
	require.NoError(t, err)
	require.Empty(t, maiList)
	admin, err := svc.CreateExport(ctx, 9, capture.ExportRequest{Format: capture.FormatATIF}, nil)
	require.NoError(t, err)
	_, err = svc.SelfExportWithLinks(ctx, 9, 42, admin.ID, time.Minute)
	require.ErrorIs(t, err, capture.ErrNotFound, "an administrator's export is not a member's")
	all, err := svc.Exports(ctx, 9)
	require.NoError(t, err)
	require.Len(t, all, 2)
	scopes := map[string]string{}
	for _, row := range all {
		scopes[row.ID] = row.Scope + "|" + row.CreatedByEmail
	}
	require.Equal(t, "self|james@acme.test", scopes[e.ID])
	require.Equal(t, "org|", scopes[admin.ID])

	// Mai's own export of the shared session holds only her step.
	require.True(t, x.RunOnce(ctx)) // the admin export
	em, err := svc.CreateSelfExport(ctx, 9, 43, window)
	require.NoError(t, err)
	require.True(t, x.RunOnce(ctx))
	dm, err := svc.SelfExportWithLinks(ctx, 9, 43, em.ID, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "done", dm.State, "%v", dm.Error)
	rawm, err := bucket.Get(ctx, dm.ObjectPrefix+"/data/part-00000.jsonl.gz")
	require.NoError(t, err)
	maiData := string(gunzipAll(t, rawm))
	require.Contains(t, maiData, "mai's secret plan")
	require.NotContains(t, maiData, "james asks about cubes")

	// A metadata-only record is counted apart, never as a step: with sess-james
	// reduced to one, only the shared session is written.
	_, err = h.DB.Exec(`UPDATE capture_records SET content_omitted = true WHERE organization_id = 9 AND session_key = 'sess-james'`)
	require.NoError(t, err)
	p, err = svc.PreviewSelfExport(ctx, 9, 42, window)
	require.NoError(t, err)
	require.Equal(t, 1, p.Sessions)
	require.Equal(t, 1, p.Steps)
	require.Equal(t, 1, p.MetadataOnly)

	// A queued export is re-checked when the worker picks it up: switching
	// member exports off, or removing the member, stops it before it writes.
	queued, err := svc.CreateSelfExport(ctx, 9, 42, window)
	require.NoError(t, err)
	st.MemberSelfExport = false
	_, err = svc.UpdateSettings(ctx, st)
	require.NoError(t, err)
	require.True(t, x.RunOnce(ctx))
	stopped, err := svc.SelfExportWithLinks(ctx, 9, 42, queued.ID, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "failed", stopped.State)
	require.Empty(t, stopped.ObjectPrefix, "nothing was written")

	st.MemberSelfExport = true
	_, err = svc.UpdateSettings(ctx, st)
	require.NoError(t, err)
	queued, err = svc.CreateSelfExport(ctx, 9, 42, window)
	require.NoError(t, err)
	_, err = h.DB.Exec(`DELETE FROM organization_members WHERE organization_id = 9 AND user_id = 42`)
	require.NoError(t, err)
	require.True(t, x.RunOnce(ctx))
	removed, err := h.DB.Query(`SELECT state FROM capture_exports WHERE id = $1`, queued.ID)
	require.NoError(t, err)
	defer removed.Close()
	require.True(t, removed.Next())
	var state string
	require.NoError(t, removed.Scan(&state))
	require.NoError(t, removed.Err())
	require.Equal(t, "failed", state, "a removed member's queued export does not run")
}
