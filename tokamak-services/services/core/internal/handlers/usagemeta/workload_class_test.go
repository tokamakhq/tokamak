package usagemeta

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/usagetracking"
)

// TestNormalizeWorkloadClass pins the shape rule the column's CHECK enforces,
// so a value that would fail the constraint is dropped here and never fails a
// whole usage batch on the hot path.
func TestNormalizeWorkloadClass(t *testing.T) {
	for raw, want := range map[string]string{
		"reasoning":           "reasoning",
		"  Reasoning ":        "reasoning",
		"agentic/code-review": "agentic/code-review",
		"big-t:tier-2":        "big-t:tier-2",
		"v1.2_batch":          "v1.2_batch",
	} {
		got, ok := NormalizeWorkloadClass(raw)
		if !ok || got != want {
			t.Errorf("Normalize(%q) = %q,%v want %q,true", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "   ", "-leading-dash", "has space", "semi;colon", "x" + string(make([]byte, 64)), "ünïcode"} {
		if got, ok := NormalizeWorkloadClass(raw); ok {
			t.Errorf("Normalize(%q) accepted as %q", raw, got)
		}
	}
	long := "a"
	for len(long) < 64 {
		long += "b"
	}
	if _, ok := NormalizeWorkloadClass(long); !ok {
		t.Error("64 characters is the limit and must pass")
	}
	if _, ok := NormalizeWorkloadClass(long + "c"); ok {
		t.Error("65 characters must fail")
	}
}

func TestCollect_WorkloadClassReachesTheEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Request.Header.Set(WorkloadClassHeader, " Agentic ")
	var e usagetracking.UsageEvent
	Collect(c).Apply(&e)
	if e.WorkloadClass == nil || *e.WorkloadClass != "agentic" {
		t.Fatalf("workload class = %v, want agentic", e.WorkloadClass)
	}

	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	var e2 usagetracking.UsageEvent
	Collect(c2).Apply(&e2)
	if e2.WorkloadClass != nil {
		t.Errorf("absent header must leave the class nil, got %q", *e2.WorkloadClass)
	}
}
