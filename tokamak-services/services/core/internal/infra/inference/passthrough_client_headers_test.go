package inference

import (
	"net/http"
	"testing"
)

// Tokamak client labels (launch id, tags, capture choice) are core's inputs and
// never reach the provider; ordinary custom headers still do.
func TestCopyForwardableHeadersDropsTokamakClientLabels(t *testing.T) {
	src := http.Header{}
	src.Set("X-Tokamak-Launch-Id", "lch_1")
	src.Add("X-Tokamak-Tag", "exp-42")
	src.Set("Tokamak-Tag", "alias")
	src.Set("X-Tokamak-Capture", "off")
	src.Set("Anthropic-Beta", "tools-2024")
	dst := http.Header{}
	copyForwardableHeaders(src, dst)
	for _, h := range []string{"X-Tokamak-Launch-Id", "X-Tokamak-Tag", "Tokamak-Tag", "X-Tokamak-Capture"} {
		if dst.Get(h) != "" {
			t.Fatalf("%s forwarded upstream: %q", h, dst.Get(h))
		}
	}
	if dst.Get("Anthropic-Beta") != "tools-2024" {
		t.Fatalf("ordinary header dropped: %v", dst)
	}
}
