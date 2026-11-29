package middlewares

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/capture"
)

// debugBodyCap bounds every body the DEBUG logger keeps. A full-body log line
// is a second, unmanaged copy of the same prompts data capture governs, so it
// keeps a head only, with the same secret shapes masked (data-capture.md §9).
const debugBodyCap = 4 << 10

// responseBodyWriter wraps gin.ResponseWriter to keep the head of the response.
type responseBodyWriter struct {
	gin.ResponseWriter
	body  *bytes.Buffer
	total int
}

func (w *responseBodyWriter) Write(b []byte) (int, error) {
	w.total += len(b)
	if room := debugBodyCap - w.body.Len(); room > 0 {
		if len(b) > room {
			w.body.Write(b[:room])
		} else {
			w.body.Write(b)
		}
	}
	return w.ResponseWriter.Write(b)
}

// boundedForLog masks secret shapes in a body head and marks truncation.
func boundedForLog(head string, total int) string {
	if len(head) > debugBodyCap {
		head = head[:debugBodyCap]
	}
	head, _ = capture.RedactString(head)
	if total > len(head) {
		head += fmt.Sprintf("... [truncated, total %dB]", total)
	}
	return head
}

// DebugRequestResponse logs full request and response details at Debug level.
// Only active when the logger's level is set to Debug or lower.
func DebugRequestResponse(logger zerolog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if logger.GetLevel() > zerolog.DebugLevel {
			c.Next()
			return
		}

		requestID := RequestIDFromContext(c)

		// --- Capture request ---
		headers := make(map[string]string, len(c.Request.Header))
		for k, v := range c.Request.Header {
			lk := strings.ToLower(k)
			if lk == "authorization" || lk == "x-api-key" {
				headers[k] = maskSecret(v[0])
			} else {
				headers[k] = strings.Join(v, ", ")
			}
		}

		var requestBody string
		if c.Request.Body != nil {
			bodyBytes, err := io.ReadAll(c.Request.Body)
			if err == nil {
				requestBody = boundedForLog(string(bodyBytes), len(bodyBytes))
				c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
			}
		}

		logger.Debug().
			Str("request_id", requestID).
			Str("method", c.Request.Method).
			Str("path", c.Request.URL.Path).
			Str("query", c.Request.URL.RawQuery).
			Interface("headers", headers).
			Str("request_body", requestBody).
			Msg("[DEBUG] incoming request")

		// --- Capture response ---
		writer := &responseBodyWriter{
			ResponseWriter: c.Writer,
			body:           &bytes.Buffer{},
		}
		c.Writer = writer

		c.Next()

		contentType := c.Writer.Header().Get("Content-Type")
		logger.Debug().
			Str("request_id", requestID).
			Int("status", c.Writer.Status()).
			Str("content_type", contentType).
			Str("response_body", boundedForLog(writer.body.String(), writer.total)).
			Msg("[DEBUG] outgoing response")
	}
}

// maskSecret masks a secret string, showing only the first 8 and last 4 characters.
func maskSecret(s string) string {
	if len(s) <= 12 {
		return "***"
	}
	return s[:8] + "***" + s[len(s)-4:]
}
