// Package guardrailhook is the request-path glue of guardrails: it puts the
// guardrail service on the gin context, screens a forward's body once per
// request, and writes the refusal when a rule blocks. An organization with
// guardrails off (or no policy) costs one cached lookup and the body is
// forwarded byte-for-byte.
package guardrailhook

import (
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/inferencemetrics"
)

const (
	serviceKey = "tokamak.guardrail.service"
	resultKey  = "tokamak.guardrail.result"
)

// Middleware puts the guardrail service on every request's context.
func Middleware(svc *guardrail.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc != nil {
			c.Set(serviceKey, svc)
		}
		c.Next()
	}
}

func serviceFrom(c *gin.Context) *guardrail.Service {
	if c == nil {
		return nil
	}
	v, ok := c.Get(serviceKey)
	if !ok {
		return nil
	}
	svc, _ := v.(*guardrail.Service)
	return svc
}

// UnscreenedVoiceRefused reports whether a request whose audio cannot be
// screened (a file transcription) must be refused for orgID: a policy applies
// to the caller's key and does not allow unscreened voice
// (guardrail.Policy.AllowUnscreenedVoice). A policy that cannot be resolved is
// left to Screen, which applies the organization's fail mode as for text.
func UnscreenedVoiceRefused(c *gin.Context, orgID uint) bool {
	svc := serviceFrom(c)
	if svc == nil || orgID == 0 {
		return false
	}
	var principal contract.Principal
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		principal = ar.Principal
	}
	rt, err := svc.Resolve(c.Request.Context(), orgID, principal.APIKeyID)
	if err != nil {
		return false
	}
	return !rt.AllowsUnscreenedVoice()
}

// Outcome is what screening decided for the forward.
type Outcome struct {
	// Body is what to forward (the caller's bytes unless a mask/cloak applied).
	Body []byte
	// Output screens and restores the answer; nil when nothing to do.
	Output *guardrail.OutputPlan
	// Handled means the response was already written (block, fail-closed).
	Handled bool
}

type memo struct {
	out *Outcome
}

// Screen runs the input stage once per request. raw is the caller's body;
// path is the forward's upstream suffix (/chat/completions, /messages, …).
func Screen(c *gin.Context, orgID uint, raw []byte, path, model string) *Outcome {
	if v, ok := c.Get(resultKey); ok {
		if m, ok := v.(*memo); ok {
			return m.out
		}
	}
	out := screen(c, orgID, raw, path, model)
	c.Set(resultKey, &memo{out: out})
	return out
}

func screen(c *gin.Context, orgID uint, raw []byte, path, model string) (out *Outcome) {
	out = &Outcome{Body: raw}
	svc := serviceFrom(c)
	if svc == nil || orgID == 0 || len(raw) == 0 {
		return out
	}
	dialect := guardrail.DialectForPath(path)
	refuseUnavailable := func(reason string, err any) {
		log.Error().Interface("error", err).Uint("org", orgID).Str("path", path).Msg("[guardrail] " + reason)
		if svc.FailClosed(orgID) {
			status, body := guardrail.UnavailableBody(dialect)
			c.Header("Retry-After", "2")
			c.Data(status, "application/json", body)
			inferencemetrics.ObserveReject(inferencemetrics.StageGuard, guardrail.CodeUnavailable)
			out.Handled = true
		}
	}
	var principal contract.Principal
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		principal = ar.Principal
	}
	// Registered before Resolve so a panic while loading or compiling a policy
	// follows the organization's fail mode too, not gin's 500.
	defer func() {
		if r := recover(); r != nil {
			out = &Outcome{Body: raw}
			refuseUnavailable("screening panicked; forwarding unscreened unless the org fails closed", r)
		}
	}()
	rt, err := svc.Resolve(c.Request.Context(), orgID, principal.APIKeyID)
	if err != nil {
		refuseUnavailable("policy resolution failed; forwarding unscreened unless the org fails closed", err.Error())
		return out
	}
	if rt == nil {
		return out
	}
	meta := guardrail.EventMeta{APIKeyID: principal.APIKeyID, Route: c.Request.URL.Path, Model: model,
		Client: c.GetHeader("User-Agent")}
	if principal.ID > 0 {
		meta.UserID = strconv.FormatInt(principal.ID, 10)
	}
	if id := c.Writer.Header().Get("X-Tokamak-Execution-Id"); id != "" {
		meta.ExecutionID = id
	}
	started := time.Now()
	res := rt.Input(raw, path, meta)
	c.Header(guardrail.HeaderName, res.Header)
	if res.Count > 0 {
		c.Header(guardrail.HeaderCountName, strconv.Itoa(res.Count))
	}
	log.Debug().Uint("org", orgID).Str("policy", rt.Policy.Policy.Name).Str("decision", res.Header).
		Int("matches", res.Count).Dur("elapsed", time.Since(started)).Msg("[guardrail] screened")
	if res.Blocked() {
		status, body := guardrail.RefusalBody(dialect, rt.Policy.Policy.Name, res.Decision.Block, guardrail.StageInput)
		c.Data(status, "application/json", body)
		inferencemetrics.ObserveReject(inferencemetrics.StageGuard, guardrail.CodeBlocked)
		out.Handled = true
		return out
	}
	out.Body = res.Body
	out.Output = res.Output
	return out
}
