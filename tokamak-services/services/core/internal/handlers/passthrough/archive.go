package passthrough

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/idgen"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/infra/inference"
)

// ArchiveHook returns the Admission.Archive callback that files a forward with
// the request archive, or nil when archival is off — so a caller can assign it
// unconditionally and the forward captures a response head only when it will
// be used.
//
// The archive sees exactly what went upstream (the rewritten request bytes) and
// the first ArchiveCaptureBytes of what came back. A body that is not JSON — an
// SSE stream, or a truncated head — is stored as a JSON string rather than
// dropped, so the record is always well-formed and always says what the client
// received, even when it cannot say all of it.
func ArchiveHook(svc *archive.Service, c *gin.Context, userID uint, model, providerName, requestType string) func(usage *inference.PassthroughUsage, requestBody []byte) {
	if svc == nil || !svc.IsEnabled() {
		return nil
	}
	var clientName *string
	if c != nil {
		if cn := c.GetHeader("X-Client-Name"); cn != "" {
			clientName = &cn
		}
	}
	return func(usage *inference.PassthroughUsage, requestBody []byte) {
		requestID, err := idgen.GenerateSecureID("arc", 16)
		if err != nil {
			return
		}
		payload := &archive.ArchivePayload{
			RequestID: requestID,
			UserID:    fmt.Sprintf("%d", userID),
			Model:     strings.ToLower(model),
			Provider:  providerName,
			Timestamp: time.Now(),
			Request:   asJSON(requestBody),
			Metadata:  archive.ArchiveMetadata{ClientName: clientName, RequestType: requestType},
		}
		if usage != nil {
			payload.Response = asJSON(usage.BodyHead)
			payload.Usage = archive.ArchiveUsage{
				PromptTokens:     usage.PromptTokens,
				CompletionTokens: usage.CompletionTokens,
				TotalTokens:      usage.PromptTokens + usage.CompletionTokens,
			}
			payload.Metadata.Stream = strings.Contains(strings.ToLower(usage.ResponseHeader.Get("Content-Type")), "text/event-stream")
		}
		if payload.Response == nil {
			payload.Response = asJSON(nil)
		}
		svc.Enqueue(payload)
	}
}

// asJSON keeps valid JSON as is, wraps anything else (an SSE stream, a
// truncated head) as a JSON string so the archive record marshals, and records
// an absent body as null.
func asJSON(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`null`)
	}
	if json.Valid(b) {
		return json.RawMessage(b)
	}
	quoted, err := json.Marshal(string(b))
	if err != nil {
		return json.RawMessage(`null`)
	}
	return json.RawMessage(quoted)
}
