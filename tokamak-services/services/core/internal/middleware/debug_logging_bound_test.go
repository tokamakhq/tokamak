package middlewares

import (
	"strings"
	"testing"
)

func TestBoundedForLogCapsAndMasks(t *testing.T) {
	body := `{"key":"sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"}` + strings.Repeat("x", 10000)
	out := boundedForLog(body, len(body))
	if strings.Contains(out, "sk-ant-api03") {
		t.Fatal("secret survived in the debug log")
	}
	if len(out) > debugBodyCap+64 || !strings.Contains(out, "[truncated, total") {
		t.Fatalf("body not bounded: %d bytes", len(out))
	}
}
