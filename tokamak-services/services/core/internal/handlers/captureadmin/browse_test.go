package captureadmin

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func queryContext(t *testing.T, rawQuery string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/active-org/captures?"+rawQuery, nil)
	return c, rec
}

func TestParseTimeFormats(t *testing.T) {
	zero, err := parseTime("")
	require.NoError(t, err)
	require.True(t, zero.IsZero(), "absent is the zero time")

	// What the web sends: Date.prototype.toISOString, and RFC3339 from JSON.
	for _, v := range []string{"2026-09-01T00:00:00.000Z", "2026-09-01T00:00:00Z", "2026-09-01T07:00:00+07:00"} {
		got, err := parseTime(v)
		require.NoError(t, err, v)
		require.True(t, got.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)), v)
	}
	got, err := parseTime("2026-09-01")
	require.NoError(t, err)
	require.True(t, got.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)))

	for _, v := range []string{"yesterday", "2026-13-01", "1727740800", "2026/09/01"} {
		_, err := parseTime(v)
		require.Error(t, err, v)
	}
}

func TestMalformedRangeIsABadRequest(t *testing.T) {
	c, rec := queryContext(t, "from=2026-09-01T00:00:00Z&to=not-a-time")
	_, err := filterFrom(c)
	require.ErrorContains(t, err, "to must be")
	require.True(t, badRange(c, err))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	c, _ = queryContext(t, "from=2026-09-01T00:00:00.000Z")
	f, err := filterFrom(c)
	require.NoError(t, err)
	require.False(t, badRange(c, err))
	require.False(t, f.From.IsZero())
	require.True(t, f.To.IsZero())
}

// The preview reads the same selection the create-export body carries,
// session_keys included (case kept: a session key is an opaque client id).
func TestPreviewRequestReadsSessionKeys(t *testing.T) {
	c, _ := queryContext(t, "from=2026-09-01T00:00:00.000Z&to=2026-09-30T00:00:00.000Z&tags=Task:A,exp-1&user_ids=42"+
		"&session_keys=Sess-A,%20sess-b%20,&format=lerobot&media=omit&resolved_only=true&max_turns=12&max_tokens=900&drop_limit_exits=true&one_per_task=true")
	req, err := previewRequestFrom(c)
	require.NoError(t, err)
	require.Equal(t, []string{"Sess-A", "sess-b"}, req.SessionKeys)
	require.Equal(t, []string{"task:a", "exp-1"}, req.Tags)
	require.Equal(t, []string{"42"}, req.UserIDs)
	require.Equal(t, "lerobot", req.Format)
	require.Equal(t, "omit", req.Media)
	require.True(t, req.Filters.ResolvedOnly)
	require.Equal(t, 12, req.Filters.MaxTurns)
	require.Equal(t, 900, req.Filters.MaxTokens)
	require.True(t, req.Filters.DropLimitExits, "drop_limit_exits reaches the preview so upper_bound is set")
	require.True(t, req.Filters.OnePerTask)
	require.True(t, req.To.Equal(time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)))

	c, _ = queryContext(t, "")
	req, err = previewRequestFrom(c)
	require.NoError(t, err)
	require.Empty(t, req.SessionKeys)

	c, _ = queryContext(t, "from=last-week")
	_, err = previewRequestFrom(c)
	require.ErrorContains(t, err, "from must be")
}
