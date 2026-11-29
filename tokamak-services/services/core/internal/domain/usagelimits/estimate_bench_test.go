package usagelimits

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// estimateFixtureBody builds a realistic Chat Completions request body of
// roughly size bytes: JSON-escaped prose and code with HTML-significant
// characters, multi-byte UTF-8 and U+2028, as a client would send it.
func estimateFixtureBody(size int) []byte {
	chunks := []string{
		"Please review this function:\n", "func f(a, b int) bool { return a < b && b > 0 }\n",
		"Größe ändern ", "日本語のテキストを含む ", "emoji 🚀🔥 ", "line\u2028sep ", "<script>alert(\"x\")</script> ",
		"path C:\\Users\\x ", "tab\tseparated\tvalues ", "plain ascii prose that makes up most of a prompt. ",
	}
	var messages []map[string]any
	total := 0
	for i := 0; total < size; i++ {
		var sb strings.Builder
		for j := 0; j < 8; j++ {
			sb.WriteString(chunks[(i*8+j)%len(chunks)])
		}
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{"role": role, "content": sb.String()})
		total += sb.Len() + 32
	}
	raw, err := json.Marshal(map[string]any{"model": "tokamak-1-preview", "stream": true, "messages": messages,
		"stream_options": map[string]any{"include_usage": true}})
	if err != nil {
		panic(err)
	}
	return raw
}

var estimateBenchSizes = []int{4 << 10, 50 << 10, 118 << 10, 256 << 10}

// BenchmarkEstimateJSONTokensBody measures the estimate exactly as the
// passthrough call site invokes it on a captured request body.
func BenchmarkEstimateJSONTokensBody(b *testing.B) {
	for _, size := range estimateBenchSizes {
		raw := estimateFixtureBody(size)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				if EstimateJSONTokens(string(raw)) <= 0 {
					b.Fatal("zero estimate")
				}
			}
		})
	}
}
