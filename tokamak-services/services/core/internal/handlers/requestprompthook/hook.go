// Package requestprompthook is the request-path glue of request prompt
// staging (domain/requestprompt): it reads the service off the gin context,
// decides per request, and hands the turns to the service's non-blocking
// writer. It never blocks, never fails a request, and does nothing when the
// organization has prompt summaries off.
package requestprompthook

import (
	"bytes"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/requestprompt"
	"tokamak/core/internal/handlers/usagemeta"
	middlewares "tokamak/core/internal/middleware"
)

const serviceKey = "tokamak.requestprompt.service"

// Middleware puts the service on every request's context so the inference
// path can find it without carrying the dependency.
func Middleware(svc *requestprompt.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.Available() {
			c.Set(serviceKey, svc)
		}
		c.Next()
	}
}

func serviceFrom(c *gin.Context) *requestprompt.Service {
	if c == nil {
		return nil
	}
	v, ok := c.Get(serviceKey)
	if !ok {
		return nil
	}
	svc, _ := v.(*requestprompt.Service)
	return svc
}

// Observe stages the prompts of a request that continues a conversation the
// client named no session for (usagemeta.ConversationFor), under the
// organization and owner its usage row is written for. body is the bytes the
// forward sends, so a guardrail mask or cloak applies to what is kept.
//
// Only a person's own key qualifies: an assigned agent key, or any principal
// that is not an API key, stages nothing, so product traffic served on behalf
// of others is never summarised as a member's work.
func Observe(c *gin.Context, orgID, userID uint, body []byte) {
	svc := serviceFrom(c)
	if svc == nil || orgID == 0 || userID == 0 {
		return
	}
	if !middlewares.IsAPIKeyPrincipal(c) || middlewares.AgentAttributionFromContext(c) != nil {
		return
	}
	conv, sessionID := usagemeta.ConversationFor(c)
	if sessionID == "" {
		return
	}
	if !svc.Enabled(c.Request.Context(), orgID) {
		return
	}
	if raw, ok := middlewares.RawBody(c); !ok || !bytes.Equal(raw, body) {
		// The protected body is what may be kept; its turns sit at the same
		// positions, and its opening turn still anchors the session derived
		// from the caller's bytes.
		conv = usagemeta.ConversationFromBody(body)
	}
	rowID := clientsessions.RowID(orgID, userID, sessionID)
	now := time.Now().UTC()
	var captures []requestprompt.Capture
	for _, t := range []*usagemeta.Turn{conv.First, conv.Latest} {
		if t == nil || t.Text == "" || (len(captures) > 0 && t.Index == conv.First.Index) {
			continue
		}
		captures = append(captures, requestprompt.Capture{EventID: requestprompt.EventID(rowID, t.Index, t.Text),
			OrganizationID: orgID, UserID: userID, SessionRowID: rowID, OccurredAt: now, Prompt: t.Text})
	}
	// The opening turn rides on every request; Stage skips event ids this
	// replica already wrote, so it costs no write slot after the first.
	svc.Stage(captures)
}
