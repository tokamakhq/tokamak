package trafficguard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/handlers/refusaldialect"
	middlewares "tokamak/core/internal/middleware"
)

// unknownModelKey marks a request the model gate (handlers/modelgate) proved
// names a model nothing can serve: not the platform catalog, not the
// organization's own keys. Such a request is answered 404 by its dialect
// handler, so traffic-guard lets it through without the capacity transaction.
const unknownModelKey = "tokamak.trafficguard.unknown_model"

// ErrUnknownModelForward is the refusal passthrough.Forward writes if a
// request exempted as an unknown model ever reaches an upstream forward. It
// cannot happen while the gate and the handlers agree (they read one
// per-request resolution memo); the check exists so that a future drift
// fails closed, as a 503, instead of serving a request that skipped the
// guard.
var ErrUnknownModelForward = errors.New("request exempted from traffic-guard as an unknown model reached a forward")

// ExemptUnknownModel is the model gate's mark (see unknownModelKey). Only the
// gate may call it, and only after proving the model unservable.
func ExemptUnknownModel(c *gin.Context) { c.Set(unknownModelKey, true) }

// ExemptedAsUnknownModel reports the mark. passthrough.Forward refuses such a
// request (ErrUnknownModelForward).
func ExemptedAsUnknownModel(c *gin.Context) bool { return c != nil && c.GetBool(unknownModelKey) }

// Protect generations, not model-list, identity, login or polling reads.
// A realtime session is opened with a GET (the WebSocket upgrade), so it is
// the one generation that is not a POST.
func IsGeneration(method, path string) bool {
	if method == http.MethodGet {
		return path == "/v1/realtime"
	}
	if method != http.MethodPost {
		return false
	}
	switch path {
	case "/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/images/generations", "/v1/images/edits", "/v1/systemone",
		"/v1/audio/transcriptions", "/v1/audio/speech", "/v1/realtime/calls", "/v1/web_search", "/v1/web_fetch":
		return true
	}
	return false
}

func Middleware(service *trafficlimit.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if service == nil || !IsGeneration(c.Request.Method, c.FullPath()) {
			c.Next()
			return
		}
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok {
			inferencemetrics.ObserveReject(inferencemetrics.StageGuard, inferencemetrics.CodeAuthenticationRequired)
			c.AbortWithStatusJSON(401, gin.H{"error": "authentication_required"})
			return
		}
		// A request for a model nothing can serve pays no capacity
		// transaction: its handler answers 404 before any upstream work. The
		// consequence, stated because it is deliberate: such requests are
		// not counted in RPM windows and write no lease rows.
		if ExemptedAsUnknownModel(c) {
			c.Next()
			return
		}
		p := ar.Principal
		org := fmt.Sprint(p.OrgID)
		buckets := []trafficlimit.Bucket{service.Bucket("organization", org), service.Bucket("user", org+":"+fmt.Sprint(p.ID))}
		if p.TeamID > 0 {
			buckets = append(buckets, service.Bucket("team", org+":"+fmt.Sprint(p.TeamID)))
		}
		if p.APIKeyID != "" {
			buckets = append(buckets, service.Bucket("key", p.APIKeyID))
		}
		// Two separate questions, and conflating them is what let the rate kill
		// switch leak a refusal it was supposed to retire:
		//
		//   counts    — is any TPM window counting? Independent of the switch,
		//               because a switch suppresses refusals, never accounting.
		//   mustBound — may an unbounded request be REFUSED? This is the one
		//               the switch turns off.
		tokens := int64(-1)
		counts, mustBound := false, false
		for _, b := range buckets {
			counts = counts || b.CountsTokens()
			mustBound = mustBound || b.EnforcesTokenBound()
		}
		if counts && (trafficlimit.IsVoicePath(c.FullPath()) || trafficlimit.IsWebToolPath(c.FullPath())) {
			// Voice requests carry audio, not a max_tokens, and a web search
			// or fetch spends no model tokens: bounded at zero tokens and
			// counted by request (trafficlimit voicePlan). The body is not
			// read; a WebSocket upgrade has none.
			tokens = planReservation(c, c.FullPath(), nil).For(nil)
		} else if counts {
			// An Images API edit is OpenAI's multipart form, bounded from its
			// own fields (trafficlimit.ImagesTokenReservation); every other
			// generation is JSON or unbounded.
			contentType := c.ContentType()
			readable := contentType == "application/json" ||
				(trafficlimit.IsImagesPath(c.FullPath()) && contentType == "multipart/form-data")
			if !readable {
				if mustBound {
					rejectAtGuard(c, trafficlimit.ErrUnbounded)
					return
				}
				// Falls through unbounded; see the note below on what that
				// costs.
			} else {
				raw, err := guardBody(c)
				if err != nil || len(raw) > 32*1024*1024 {
					inferencemetrics.ObserveReject(inferencemetrics.StageGuard, inferencemetrics.CodeRequestTooLarge)
					c.AbortWithStatusJSON(413, gin.H{"error": "request_too_large"})
					return
				}
				// Per-dialect: a System One body has no max_tokens and is
				// bounded from its questions instead; a multipart image edit
				// is read with its Content-Type boundary. The passthrough
				// capacity reservation uses the same dispatch, so the two
				// layers agree.
				tokens = planReservation(c, c.FullPath(), raw).For(raw)
			}
		}

		// THE EXCEPTION to "a switch suppresses the refusal, never the
		// accounting", stated here because it is the one place the invariant
		// does not hold.
		//
		// A request TokenReservation cannot bound — a non-JSON body, a
		// multimodal or server-side-history payload, or simply one that
		// declared no max_tokens — reaches Acquire as -1 and is counted as
		// zero. With the rate switch ON such a request is refused instead, so
		// the gap only exists while enforcement is off: for its duration the
		// minute's token window UNDERCOUNTS, and re-enabling the switch resumes
		// against that undercount for the remainder of the current minute.
		//
		// Nothing better is available. Every number that could be put here
		// would be invented, and an invented token figure is worse than a known
		// and bounded gap — TPM limits are the one dimension where guessing
		// high throttles real traffic and guessing low is the same undercount
		// with extra steps. The request count is exact regardless.
		acquireStart := time.Now()
		lease, err := service.Acquire(c.Request.Context(), buckets, tokens)
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionTrafficAcquire, CapacityOutcome(err), acquireStart)
		if err != nil {
			rejectAtGuard(c, err)
			return
		}
		defer lease.Release()
		ctx, cancel := lease.KeepAlive(c.Request.Context())
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// guardBody returns the request body for the token reservation. The model gate
// runs first and has usually captured it already (middlewares.CaptureRawBody);
// reading that copy saves a second 32 MiB-bounded buffer. A body the capture
// found too large reads as too large here too. Otherwise the body is read and
// put back, as before the gate existed.
func guardBody(c *gin.Context) ([]byte, error) {
	if raw, ok := middlewares.RawBody(c); ok {
		return raw, nil
	}
	if middlewares.RawBodyTooLarge(c) {
		return nil, errors.New("request body too large")
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 32*1024*1024+1))
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	return raw, err
}

// reservationKey memoizes the token-reservation parse of the captured body:
// traffic-guard makes it, the passthrough forward
// reuses it through ReservationFor.
const reservationKey = "tokamak.trafficguard.reservation_plan"

type reservationMemo struct {
	raw       []byte
	estimator string
	plan      trafficlimit.ReservationPlan
}

func sameBytes(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func planReservation(c *gin.Context, path string, raw []byte) trafficlimit.ReservationPlan {
	var plan trafficlimit.ReservationPlan
	if boundary := multipartBoundary(c, path); boundary != "" {
		plan = trafficlimit.PlanImagesReservation(raw, boundary)
	} else {
		plan = trafficlimit.PlanReservation(path, raw)
	}
	if c != nil {
		c.Set(reservationKey, &reservationMemo{raw: raw, estimator: trafficlimit.Estimator(path), plan: plan})
	}
	return plan
}

// ReservationFor is trafficlimit.TokenReservationForDialect(path, body) for
// the body a forward sends, where raw is the request's captured body and body
// is raw or its rewrite. When traffic-guard already planned this very raw
// buffer under the same estimator, the plan is reused and body is not parsed
// again; otherwise it is computed from body as before.
func ReservationFor(c *gin.Context, path string, raw, body []byte) int64 {
	if c != nil {
		if v, ok := c.Get(reservationKey); ok {
			if m, ok := v.(*reservationMemo); ok && sameBytes(m.raw, raw) && m.estimator == trafficlimit.Estimator(path) {
				return m.plan.For(body)
			}
		}
	}
	if boundary := multipartBoundary(c, path); boundary != "" {
		return trafficlimit.PlanImagesReservation(body, boundary).For(body)
	}
	return trafficlimit.TokenReservationForDialect(path, body)
}

// multipartBoundary is the Content-Type boundary of an Images API edit, ""
// for every other request. The body's own delimiter line is never used: the
// upstream parses the form with the header's boundary, so this layer must too.
func multipartBoundary(c *gin.Context, path string) string {
	if c == nil || c.Request == nil || !trafficlimit.IsImagesPath(path) {
		return ""
	}
	mediaType, params, err := mime.ParseMediaType(c.Request.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		return ""
	}
	return params["boundary"]
}

// CapacityOutcome classifies a capacity acquire for the admission stage
// series: a limit or bound refusal is the customer's answer (rejected); any
// other failure, such as the store being unreachable, is an error.
func CapacityOutcome(err error) inferencemetrics.Outcome {
	if err == nil {
		return inferencemetrics.OutcomeOK
	}
	var refusal *trafficlimit.Refusal
	if errors.As(err, &refusal) || errors.Is(err, trafficlimit.ErrUnbounded) {
		return inferencemetrics.OutcomeRejected
	}
	return inferencemetrics.OutcomeError
}

// rejectAtGuard counts a traffic-guard refusal and writes it.
func rejectAtGuard(c *gin.Context, err error) {
	inferencemetrics.ObserveReject(inferencemetrics.StageGuard, trafficlimit.RefusalCode(err))
	WriteError(c, err)
}

// WriteError renders a capacity error. It does not count it: the same body is
// written for traffic-guard's scopes and for the provider capacity step, and
// each caller records its own stage (inferencemetrics).
func WriteError(c *gin.Context, err error) {
	status, code, retry := 503, trafficlimit.RefusalCode(err), 2
	var refusal *trafficlimit.Refusal
	if errors.As(err, &refusal) {
		status = 429
		retry = refusal.RetryAfter
	}
	if errors.Is(err, trafficlimit.ErrUnbounded) {
		status = 422
		retry = 0
	}
	if retry > 0 {
		c.Header("Retry-After", strconv.Itoa(retry))
	}
	// The flat envelope repeats the code as its message and stays byte-for-byte
	// what it was. A route that answers in its own dialect (refusaldialect, B3)
	// gets a sentence instead, because that message is what Claude Code and omp
	// print; retryable and retry_after_seconds stay top-level siblings.
	dialect := refusaldialect.Of(c)
	message := code
	if dialect != refusaldialect.Flat {
		message = Message(code, retry)
	}
	c.AbortWithStatusJSON(status, refusaldialect.Envelope(dialect, status, code, message,
		gin.H{"retryable": retry > 0, "retry_after_seconds": retry}))
}

// Message is the sentence a dialect-shaped traffic refusal carries. It names
// the kind of limit and the wait, never the policy's numbers or other callers.
func Message(code string, retryAfter int) string {
	wait := ""
	if retryAfter > 0 {
		wait = fmt.Sprintf(" Retry after %d seconds.", retryAfter)
	}
	switch code {
	case "rate_limit":
		return "Tokamak rate limit reached for this organization, team, user or API key." + wait
	case "concurrency_limit":
		return "Too many concurrent requests for this organization, team, user or API key." + wait
	case "upstream_cooldown":
		return "The upstream provider for this request is cooling down after it rate-limited Tokamak." + wait
	case "traffic_capacity_unavailable":
		return "Tokamak could not check traffic capacity for this request." + wait
	case "traffic_token_bound_required":
		return "This organization's traffic policy needs an output token bound: send a JSON body " +
			"with max_tokens (or max_output_tokens) set."
	default:
		return "Request refused by the Tokamak traffic policy (" + code + ")." + wait
	}
}
