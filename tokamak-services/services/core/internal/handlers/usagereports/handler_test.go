package usagereports

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagereport"
)

// memStore is the smallest Store + DataReader the handler paths exercise.
type memStore struct {
	reports  map[string]usagereport.Report
	settings map[uint]usagereport.Settings
}

func (m *memStore) Create(_ context.Context, r usagereport.Report) error {
	m.reports[r.ID] = r
	return nil
}
func (m *memStore) LatestComplete(_ context.Context, org uint, mo usagereport.Month) (*usagereport.Report, error) {
	for _, r := range m.reports {
		if r.OrganizationID == org && r.Month == mo && !r.Partial && r.State != usagereport.StateFailed {
			return &r, nil
		}
	}
	return nil, nil
}
func (m *memStore) List(_ context.Context, org uint, _ int) ([]usagereport.Report, error) {
	var out []usagereport.Report
	for _, r := range m.reports {
		if r.OrganizationID == org {
			out = append(out, r)
		}
	}
	return out, nil
}
func (m *memStore) Get(_ context.Context, org uint, id string) (*usagereport.Report, error) {
	r, ok := m.reports[id]
	if !ok || r.OrganizationID != org {
		return nil, usagereport.ErrNotFound
	}
	return &r, nil
}
func (m *memStore) Claim(context.Context, time.Time, time.Time, int) (*usagereport.Report, error) {
	return nil, nil
}
func (m *memStore) Finish(context.Context, string, time.Time, []byte, bool, time.Time) (bool, error) {
	return true, nil
}
func (m *memStore) Fail(context.Context, string, time.Time, string, time.Time) error { return nil }
func (m *memStore) Settings(_ context.Context, org uint) (usagereport.Settings, error) {
	if s, ok := m.settings[org]; ok {
		return s, nil
	}
	return usagereport.DefaultSettings(org), nil
}
func (m *memStore) SaveSettings(_ context.Context, s usagereport.Settings) error {
	m.settings[s.OrganizationID] = s
	return nil
}
func (m *memStore) ScheduleCandidates(context.Context, usagereport.Month, int) ([]uint, error) {
	return nil, nil
}
func (m *memStore) PendingNotifications(context.Context, time.Time, int, int) ([]usagereport.Report, error) {
	return nil, nil
}
func (m *memStore) ClaimNotification(context.Context, string, time.Time, time.Time, time.Time, int) (*usagereport.NotificationClaim, error) {
	return nil, nil
}
func (m *memStore) MarkNotified(context.Context, string, time.Time, *time.Time, string, []string) (bool, error) {
	return false, nil
}
func (m *memStore) Recipients(context.Context, uint) ([]string, error) { return nil, nil }

func (m *memStore) Organization(_ context.Context, org uint) (usagereport.OrgInfo, error) {
	return usagereport.OrgInfo{ID: org, Name: "Acme", CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
}
func (m *memStore) Totals(context.Context, uint, time.Time, time.Time) (usagereport.Totals, error) {
	return usagereport.Totals{}, nil
}
func (m *memStore) Daily(context.Context, uint, time.Time, time.Time) ([]usagereport.DayRow, error) {
	return nil, nil
}
func (m *memStore) Teams(context.Context, uint, time.Time, time.Time) ([]usagereport.TeamUsage, error) {
	return nil, nil
}
func (m *memStore) TeamRoster(context.Context, uint) ([]usagereport.TeamRoster, error) {
	return nil, nil
}
func (m *memStore) Models(context.Context, uint, time.Time, time.Time) ([]usagereport.ModelUsage, error) {
	return nil, nil
}
func (m *memStore) Members(context.Context, uint, time.Time, time.Time) ([]usagereport.MemberUsage, error) {
	return nil, nil
}
func (m *memStore) Sessions(context.Context, uint, time.Time, time.Time) (usagereport.SessionTotals, error) {
	return usagereport.SessionTotals{}, nil
}

type features map[uint]bool

func (f features) FeatureEnabled(_ context.Context, org uint, key string) (bool, error) {
	return key == usagereport.FeatureKey && f[org], nil
}

func setup(t *testing.T, on bool) (*gin.Engine, *memStore) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := &memStore{reports: map[string]usagereport.Report{}, settings: map[uint]usagereport.Settings{}}
	svc := usagereport.NewService(store, usagereport.NewBuilder(store, nil, nil, nil), store, nil, "", zerolog.Nop()).
		WithClock(func() time.Time { return time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC) })
	h := NewHandler(svc, features{7: on, 8: true})
	r := gin.New()
	r.Use(func(c *gin.Context) {
		org := int64(7)
		if v := c.GetHeader("X-Test-Org"); v == "8" {
			org = 8
		}
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 23, OrgID: org}})
	})
	r.GET("/r", h.List)
	r.POST("/r", h.Create)
	r.GET("/r/:reportId", h.Get)
	r.GET("/r/:reportId/report.html", h.HTML)
	r.GET("/r/:reportId/report.zip", h.Zip)
	r.GET("/s", h.GetSettings)
	r.PUT("/s", h.UpdateSettings)
	return r, store
}

func do(r *gin.Engine, method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestFeatureOffListsButRefusesTheRest(t *testing.T) {
	r, _ := setup(t, false)
	w := do(r, http.MethodGet, "/r", "")
	require.Equal(t, http.StatusOK, w.Code)
	var out listResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.False(t, out.FeatureEnabled)
	require.Empty(t, out.Reports)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/r", `{"month":"2026-09"}`},
		{http.MethodGet, "/r/6f1c2a7e-0d4b-4e8a-9b2c-3f5d6e7a8b9c", ""},
		{http.MethodGet, "/r/6f1c2a7e-0d4b-4e8a-9b2c-3f5d6e7a8b9c/report.html", ""},
		{http.MethodGet, "/s", ""},
		{http.MethodPut, "/s", `{"email_admins":true}`},
	} {
		w := do(r, c.method, c.path, c.body)
		require.Equal(t, http.StatusForbidden, w.Code, c.path)
		require.Contains(t, w.Body.String(), "feature_disabled")
	}
}

func TestCreateValidatesAndConflicts(t *testing.T) {
	r, store := setup(t, true)
	for body, code := range map[string]int{
		`{}`:                  http.StatusBadRequest,
		`{"month":"2026-9"}`:  http.StatusBadRequest,
		`{"month":"2027-01"}`: http.StatusBadRequest, // has not started
		`{"month":"2024-01"}`: http.StatusBadRequest, // before the organization existed
	} {
		require.Equal(t, code, do(r, http.MethodPost, "/r", body).Code, body)
	}
	w := do(r, http.MethodPost, "/r", `{"month":"2026-09"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	var created reportDTO
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	require.Equal(t, "queued", created.State)
	require.Equal(t, "September 2026", created.Label)
	require.Equal(t, uint(23), *created.CreatedBy)
	require.Equal(t, http.StatusConflict, do(r, http.MethodPost, "/r", `{"month":"2026-09"}`).Code)

	// Not ready yet: the detail answers, the downloads refuse.
	require.Equal(t, http.StatusOK, do(r, http.MethodGet, "/r/"+created.ID, "").Code)
	require.Equal(t, http.StatusConflict, do(r, http.MethodGet, "/r/"+created.ID+"/report.html", "").Code)

	// Another organization cannot see it.
	require.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/r/"+created.ID, "", "X-Test-Org", "8").Code)
	require.Equal(t, http.StatusNotFound, do(r, http.MethodGet, "/r/not-a-uuid", "").Code)

	// Finished: both downloads stream with a file name.
	rep := store.reports[created.ID]
	snap := usagereport.Snapshot{SchemaVersion: 1, Organization: usagereport.OrgRef{ID: 7, Name: "Acme"},
		Period: usagereport.Period{Month: "2026-09", Label: "September 2026", Start: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			End: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Days: 30},
		Summary: usagereport.Summary{CostUSD: decimal.RequireFromString("12.34")}}
	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	rep.State, rep.Snapshot = usagereport.StateDone, raw
	store.reports[created.ID] = rep
	w = do(r, http.MethodGet, "/r/"+created.ID+"/report.html", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Header().Get("Content-Disposition"), "tokamak-usage-acme-2026-09.html")
	require.Contains(t, w.Body.String(), "$12.34")
	w = do(r, http.MethodGet, "/r/"+created.ID+"/report.zip", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, bytes.HasPrefix(w.Body.Bytes(), []byte("PK")), "a zip")
}

func TestSettingsPartialUpdate(t *testing.T) {
	r, _ := setup(t, true)
	require.Equal(t, http.StatusBadRequest, do(r, http.MethodPut, "/s", `{}`).Code)
	w := do(r, http.MethodPut, "/s", `{"email_admins":true}`)
	require.Equal(t, http.StatusOK, w.Code)
	var st settingsDTO
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &st))
	require.True(t, st.EmailAdmins)
	require.True(t, st.MonthlyAuto, "omitted fields keep their value")
	w = do(r, http.MethodPut, "/s", `{"monthly_auto":false}`)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &st))
	require.False(t, st.MonthlyAuto)
	require.True(t, st.EmailAdmins)
}
