package passthrough

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	middlewares "tokamak/core/internal/middleware"
)

func estimateBenchBody(size int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"model":"tokamak-1-preview","stream":true,"messages":[`)
	for i := 0; sb.Len() < size; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`{"role":"user","content":"Review: func f(a, b int) bool { return a \u003c b \u0026\u0026 b \u003e 0 }\nGröße 日本語 🚀 <b>&amp;</b> \"quoted\" C:\\path\tend."}`)
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

// BenchmarkEstimateBodyTokens measures the per-request prompt estimate the
// chat, messages and responses handlers compute from the captured raw body.
func BenchmarkEstimateBodyTokens(b *testing.B) {
	gin.SetMode(gin.TestMode)
	for _, size := range []int{4 << 10, 50 << 10, 118 << 10, 256 << 10} {
		raw := estimateBenchBody(size)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
		middlewares.CaptureRawBody(c)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				if EstimateBodyTokens(c) <= 0 {
					b.Fatal("zero estimate")
				}
			}
		})
	}
}
