package unknownmodel

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

func ctxFor(principal contract.Principal) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: principal})
	return c
}

func TestSamplerLogsOncePerCredentialPerInterval(t *testing.T) {
	var lines []logLine
	s := newSampler(time.Minute, 16)
	s.emit = func(l logLine) { lines = append(lines, l) }
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	key := ctxFor(contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "key-1"})
	other := ctxFor(contract.Principal{ID: 8, OrgID: 9, Type: contract.PrincipalUser})

	for i := 0; i < 100; i++ {
		s.record(key, "/v1/chat/completions", "ghost/model", "handler", t0.Add(time.Duration(i)*100*time.Millisecond))
	}
	s.record(other, "/v1/messages", "ghost/model", "replayed", t0)
	if len(lines) != 2 {
		t.Fatalf("%d lines in one minute, want one per credential (2)", len(lines))
	}
	s.record(key, "/v1/chat/completions", "ghost/model", "replayed", t0.Add(time.Minute))
	if len(lines) != 3 || lines[2].Suppressed != 99 {
		t.Fatalf("after the interval: %d lines, suppressed %d, want 3 lines and 99 suppressed", len(lines), lines[len(lines)-1].Suppressed)
	}
	l := lines[0]
	if l.APIKeyID != "key-1" || l.OrgID != 9 || l.UserID != 7 || l.Model != "ghost/model" || l.Path != "/v1/chat/completions" || l.AnsweredBy != "handler" {
		t.Fatalf("line = %+v", l)
	}
}

func TestSamplerTruncatesTheModelAndIsBounded(t *testing.T) {
	var lines []logLine
	s := newSampler(time.Minute, 4)
	s.emit = func(l logLine) { lines = append(lines, l) }
	long := strings.Repeat("é", 200) // 400 bytes
	s.record(ctxFor(contract.Principal{ID: 1, APIKeyID: "k"}), "/v1/chat/completions", long, "handler", time.Now())
	if got := lines[0].Model; len(got) > MaxLoggedModelBytes || !strings.HasPrefix(long, got) || len(got) < MaxLoggedModelBytes-1 {
		t.Fatalf("logged model is %d bytes, want <= %d on a rune boundary", len(got), MaxLoggedModelBytes)
	}
	if lines[0].ModelBytes != len(long) {
		t.Fatalf("model_bytes = %d, want %d", lines[0].ModelBytes, len(long))
	}
	for i := 0; i < 100; i++ {
		s.allow("k"+strings.Repeat("x", i), time.Now())
		if len(s.entries) > 4 {
			t.Fatalf("sampler grew to %d entries past its bound of 4", len(s.entries))
		}
	}
}

func TestTruncateKeepsUTF8Whole(t *testing.T) {
	if got := Truncate("abc", 8); got != "abc" {
		t.Fatal(got)
	}
	if got := Truncate("aé", 2); got != "a" {
		t.Fatalf("Truncate split a rune: %q", got)
	}
}

func TestNoteMarksTheRequest(t *testing.T) {
	c := ctxFor(contract.Principal{ID: 1})
	if Noted(c) {
		t.Fatal("noted before Note")
	}
	Note(c, "ghost/model")
	if !Noted(c) {
		t.Fatal("Note did not mark the request")
	}
}
