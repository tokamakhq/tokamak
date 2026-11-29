package usage

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 8, 25, 10, 2, 3, 456789000, time.UTC)
	cursor := encodeCursor(at, 42)

	gotAt, gotID, ok := decodeCursor(cursor)
	if !ok {
		t.Fatal("round-trip cursor rejected")
	}
	if !gotAt.Equal(at) || gotID != 42 {
		t.Fatalf("round-trip mismatch: %v %d", gotAt, gotID)
	}
}

func TestDecodeCursorRejectsGarbage(t *testing.T) {
	for _, raw := range []string{
		"not-base64!!",
		"bm9wZQ",           // base64 of "nope" — no separator
		"MjAyNnwtNQ",       // bad time
		encodeCursor(time.Now(), 0),  // id must be positive
		encodeCursor(time.Now(), -1), // negative id
	} {
		if _, _, ok := decodeCursor(raw); ok {
			t.Fatalf("cursor %q must be rejected", raw)
		}
	}
	// Empty means "first page", not an error.
	if _, _, ok := decodeCursor(""); !ok {
		t.Fatal("empty cursor must be accepted as first page")
	}
}

func TestValidKeyFilterValue(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := map[string]bool{
		"a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d": true,
		"none":       true,
		"not-a-uuid": false,
		"sk_live_x":  false,
	}
	for raw, want := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		got, ok := validKeyFilterValue(c, raw)
		if ok != want {
			t.Fatalf("validKeyFilterValue(%q) ok = %v, want %v", raw, ok, want)
		}
		if ok && got != raw {
			t.Fatalf("validKeyFilterValue(%q) = %q", raw, got)
		}
	}

	// Absent filter means "all", not an error.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage/me/activity", nil)
	if got, ok := parseKeyFilter(c); !ok || got != "" {
		t.Fatalf("empty filter must pass through: %q %v", got, ok)
	}
}
