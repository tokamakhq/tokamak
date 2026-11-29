package inference

import (
	"net/http"
	"testing"
	"time"
)

func TestRelayedRetryAfterIsCapped(t *testing.T) {
	now := time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)
	cases := map[string]string{
		"5":    "5",
		"60":   "60",
		"3600": "60",
		now.Add(10 * time.Second).Format(http.TimeFormat): now.Add(10 * time.Second).Format(http.TimeFormat),
		now.Add(2 * time.Hour).Format(http.TimeFormat):    "60",
		"soon": "soon",
	}
	for in, want := range cases {
		h := http.Header{}
		h.Set("Retry-After", in)
		capRelayedRetryAfter(h, now)
		if got := h.Get("Retry-After"); got != want {
			t.Errorf("Retry-After %q -> %q, want %q", in, got, want)
		}
	}
	h := http.Header{}
	capRelayedRetryAfter(h, now)
	if _, ok := h["Retry-After"]; ok {
		t.Fatal("an absent Retry-After must stay absent")
	}
}
