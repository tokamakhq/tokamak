// Package image serves the OpenAI Images API (/v1/images/generations and
// /v1/images/edits) as a passthrough dialect.
//
// The request is forwarded byte-for-byte to the catalog provider of the
// requested model, exactly as /v1/chat/completions, /v1/messages and
// /v1/responses are: `model` is resolved in the catalog and replaced by the
// provider's own id, and nothing else in the body is read for any purpose but
// bounding its cost. The provider's answer is relayed unchanged — the images
// as the provider returned them (b64_json), its own `usage` block, its own
// error shapes.
//
// Tokamak owns no image product here. There is no image-only provider kind,
// no default-image flag, no re-upload of the result into media storage and no
// invented token count: a second image model is one catalog row. What this
// handler adds over a plain forward is what every dialect gets — admission
// under the per_image price (passthrough.Admission.Images), the usage row,
// the usage-limit reservation, guardrails on the prompt (the JSON body as
// is; the multipart form's prompt through a JSON projection, multipartScreen)
// and data capture.
package image

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/creditgate"
	modelhandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

// usageSource is the token_usage `source` of an Images API row. Distinct from
// "proxy" so analytics can tell an image generation from a text forward: its
// cost is the per_image line, and its token counts are the provider's own
// `usage` block when it sends one (zero when it does not).
const usageSource = "image"

type providerResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

type forwardFunc func(context.Context, *gin.Context, passthrough.Forwarder, *domainmodel.Provider, string, passthrough.UsageRecorder, passthrough.Admission) (bool, error)

// ImageHandler forwards Images API requests.
type ImageHandler struct {
	forwarder        passthrough.Forwarder
	resolver         providerResolver
	usageTrackingSvc *usagetracking.Service
	usageLimitSvc    *usagelimits.Service
	archiveService   *archive.Service
	creditGate       *creditgate.Gate
	// imagesCap is TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST: the most images one
	// request may ask for. The body goes out unchanged, so a larger `n` is
	// refused where billing is enforced rather than clamped.
	imagesCap int64

	forward forwardFunc
}

// NewImageHandler is the DI constructor.
func NewImageHandler(
	cfg *config.Config,
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelhandler.ProviderHandler,
	usageTrackingSvc *usagetracking.Service,
	usageLimitSvc *usagelimits.Service,
	archiveService *archive.Service,
	creditGate *creditgate.Gate,
) *ImageHandler {
	h := &ImageHandler{
		forwarder:        inferenceProvider,
		resolver:         providerHandler,
		usageTrackingSvc: usageTrackingSvc,
		usageLimitSvc:    usageLimitSvc,
		archiveService:   archiveService,
		creditGate:       creditGate,
	}
	if cfg != nil {
		h.imagesCap = cfg.BillingMaxImagesPerRequest
	}
	return h
}

func (h *ImageHandler) forwardPassthrough() forwardFunc {
	if h.forward != nil {
		return h.forward
	}
	return passthrough.Forward
}

// Generate handles POST /v1/images/generations.
// @Summary Create an image
// @Description Forwards an OpenAI Images API generation request to the provider that serves the requested model and relays the provider's response unchanged. The body is sent byte-for-byte except that `model` is replaced by the provider's own model id; results are whatever the provider returns (gpt-image models return `b64_json`). The settled generation id is returned in the `X-Tokamak-Execution-Id` header. `model` is required; a request asking for more images than one request may produce is refused 422 for billed organizations.
// @Tags Images API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param request body object true "OpenAI image generation request; forwarded as sent"
// @Success 200 {object} object "The provider's response, unchanged"
// @Failure 400 {object} ErrorResponse "Missing body or model"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Failure 422 {object} ErrorResponse "The request cannot be bounded for billing"
// @Failure 502 {object} ErrorResponse "The provider could not be reached"
// @Router /v1/images/generations [post]
func (h *ImageHandler) Generate(c *gin.Context) {
	h.serve(c, trafficlimit.ImagesGenerationsPath, billingroute.ProducerImageGeneration)
}

// Edit handles POST /v1/images/edits.
// @Summary Edit an image
// @Description Forwards an OpenAI Images API edit request (multipart/form-data: `image`, optional `mask`, `prompt`, `model`, …) to the provider that serves the requested model and relays the provider's response unchanged. The form is sent byte-for-byte except that the `model` field is replaced by the provider's own model id.
// @Tags Images API
// @Security BearerAuth
// @Accept multipart/form-data
// @Produce json
// @Param model formData string true "Catalog model id, e.g. openai/gpt-image-2"
// @Param prompt formData string true "Edit instruction"
// @Param image formData file true "Image(s) to edit"
// @Success 200 {object} object "The provider's response, unchanged"
// @Failure 400 {object} ErrorResponse "Missing body or model"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Failure 422 {object} ErrorResponse "The request cannot be bounded for billing"
// @Failure 502 {object} ErrorResponse "The provider could not be reached"
// @Router /v1/images/edits [post]
func (h *ImageHandler) Edit(c *gin.Context) {
	h.serve(c, trafficlimit.ImagesEditsPath, billingroute.ProducerImageEdit)
}

// serve is the one path both routes take: read what bounds the cost, resolve
// the model, forward.
func (h *ImageHandler) serve(c *gin.Context, upstreamPath string, producer billingroute.Producer) {
	ctx := c.Request.Context()
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	middlewares.CaptureRawBody(c)
	raw, ok := middlewares.RawBody(c)
	if !ok {
		writeError(c, http.StatusBadRequest, fmt.Sprintf("request body is required and must be at most %d bytes", middlewares.MaxRawBodyBytes), "invalid_request")
		return
	}
	req, boundary, err := parseRequest(c, raw)
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error(), "invalid_request")
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		writeError(c, http.StatusBadRequest, "model is required", "invalid_request")
		return
	}
	// A streamed answer carries no countable data[] (the usage scanner's SSE
	// ledger has no image count), so the per_image charge would be lost; the
	// Images API is served as one JSON answer.
	if req.Stream {
		writeError(c, http.StatusBadRequest, "stream is not supported on the Images API", "invalid_request")
		return
	}

	// Only active models are served, whatever the principal. Only an unknown
	// model is a 404; any other resolver error is ours.
	providerModel, provider, err := h.resolver.SelectProviderModelForModelPublicID(ctx, model)
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		log.Error().Err(err).Str("model", model).Msg("[images] model resolution failed")
		writeError(c, http.StatusInternalServerError, "could not resolve the model", "internal_error")
		return
	}
	if err != nil || providerModel == nil || provider == nil {
		unknownmodel.Note(c, model)
		writeError(c, http.StatusNotFound, fmt.Sprintf("model not found: %s", model), "model_not_found")
		return
	}
	// Record and admit under the catalog id, not the caller's spelling (which
	// may be an alias); see passthrough.CanonicalModelKey.
	model = passthrough.CanonicalModelKey(model, providerModel)
	// Always handed to the rewrite, which leaves an already-matching value alone.
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)
	limitSubject := usagelimitguard.ResolveSubject(ctx, c, h.usageLimitSvc, user.ID)
	classification := billingroute.MustLookupProducer(producer)

	adm := passthrough.Admission{
		UpstreamModel:  upstream,
		Classification: &classification,
		Source:         usageSource,
		Gate:           h.creditGate,
		Limits:         h.usageLimitSvc,
		UserID:         user.ID,
		OrganizationID: limitSubject.OrganizationID,
		ModelKey:       model,
		ProviderModel:  providerModel,
		Provider:       provider,
		// The prompt and the other text fields; an edit's image bytes are
		// not a prompt and are not estimated as one.
		EstimatedInputTokens: estimateTextTokens(req.TextBytes),
		Images:               req.N,
		ImagesCap:            h.imagesCap,
		Archive:              passthrough.ArchiveHook(h.archiveService, c, user.ID, model, provider.DisplayName, "images"),
	}
	if req.Multipart {
		adm.RewriteBody = func(raw []byte, upstreamModel string) ([]byte, error) {
			return rewriteMultipartModel(raw, boundary, upstreamModel)
		}
		adm.Screen = multipartScreen(boundary, req)
	}
	handled, err := h.forwardPassthrough()(ctx, c, h.forwarder, provider, upstreamPath,
		func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, user.ID, model,
				provider.DisplayName, status, usage, ids)
		}, adm)
	h.finish(c, handled, err)
}

// estimateTextTokens is usagelimits.EstimateTextTokens's figure (four
// characters per token, rounded up, at least one) computed from a byte count,
// so a 32 MiB body is not copied three times to be counted. Bytes are at
// least as many as characters, so the estimate is the same or higher.
func estimateTextTokens(textBytes int64) int64 {
	if textBytes <= 0 {
		return 0
	}
	tokens := textBytes / 4
	if textBytes%4 != 0 {
		tokens++
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// parseRequest reads what bounds an Images API request's cost from the
// captured body: the model, the image count, the requested quality and the
// prompt. A JSON body is a generation; OpenAI's multipart form is an edit,
// read with the boundary the Content-Type header declares (the one the
// upstream parses with), which is returned for the rewrite and the screen.
// The body itself is never decoded into a struct — it is forwarded as sent.
func parseRequest(c *gin.Context, raw []byte) (trafficlimit.ImageRequest, string, error) {
	contentType, params, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	switch {
	case contentType == "multipart/form-data":
		boundary := params["boundary"]
		if boundary == "" {
			return trafficlimit.ImageRequest{}, "", errors.New("multipart/form-data requires a boundary parameter")
		}
		req, ok := trafficlimit.ParseMultipartImageRequest(raw, boundary)
		if !ok {
			return req, "", errors.New("request body must be a multipart/form-data form with one model field and an n between 1 and 128")
		}
		return req, boundary, nil
	case passthrough.IsJSONObjectRequest(c, raw):
		req, ok := trafficlimit.ParseImageRequest(raw)
		if !ok {
			return req, "", errors.New("n must be a whole number between 1 and 128")
		}
		// One parse per request: the model gate already read `model`.
		req.Model = passthrough.ModelOfRequest(c, raw)
		return req, "", nil
	default:
		return trafficlimit.ImageRequest{}, "", errors.New("request body must be a JSON object (generations) or a multipart/form-data form (edits)")
	}
}

func (h *ImageHandler) finish(c *gin.Context, handled bool, err error) {
	if !handled {
		writeError(c, http.StatusInternalServerError, "request was not forwarded", "internal_error")
		return
	}
	if err == nil {
		return
	}
	if creditgate.WriteAdmissionRefusal(c, err) {
		return
	}
	var forwardErr *passthrough.ForwardError
	if errors.As(err, &forwardErr) {
		writeError(c, http.StatusBadGateway, forwardErr.ClientMessage(), "upstream_error")
		return
	}
	status := http.StatusBadRequest
	switch {
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound):
		status = http.StatusNotFound
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeForbidden):
		status = http.StatusForbidden
	}
	writeError(c, status, err.Error(), "")
}

// ErrorResponse is the OpenAI error envelope this handler writes for its own
// errors (the ones that never reach a provider). Provider errors are relayed
// as the provider sent them.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is the OpenAI error object.
type ErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Code    *string `json:"code"`
	Param   *string `json:"param"`
}

func writeError(c *gin.Context, status int, message string, code string) {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusForbidden:
		typ = "permission_error"
	case status == http.StatusNotFound:
		typ = "not_found_error"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status >= 500:
		typ = "server_error"
	}
	var codePtr *string
	if code != "" {
		codePtr = &code
	}
	c.JSON(status, ErrorResponse{Error: ErrorBody{Message: message, Type: typ, Code: codePtr}})
}
