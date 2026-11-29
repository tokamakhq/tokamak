// Package audio serves the OpenAI Audio transcription API
// (POST /v1/audio/transcriptions) as a passthrough dialect.
//
// The multipart form is forwarded byte-for-byte to the catalog provider of the
// requested model, with two edits: `model` becomes the provider's own id, and
// a `text` response format is asked of upstream as `json` — the only format
// that carries usage — and rendered back as text for the client. srt and vtt
// carry no usage either and are refused; the duration-billed models this
// route serves (gpt-transcribe) do not offer them.
//
// Billing is per second of audio: admission prices per_1k_audio_input_seconds
// for an upper bound on the upload's duration (billingceiling
// DialectTranscription), and settlement rates the seconds upstream reports.
package audio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/capturehook"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/guardrailhook"
	modelhandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

// usageSource is the token_usage `source` of a transcription row.
const usageSource = "transcription"

type providerResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

type forwardFunc func(context.Context, *gin.Context, passthrough.Forwarder, *domainmodel.Provider, string, passthrough.UsageRecorder, passthrough.Admission) (bool, error)

// Handler forwards transcription requests.
type Handler struct {
	forwarder        passthrough.Forwarder
	resolver         providerResolver
	usageTrackingSvc *usagetracking.Service
	usageLimitSvc    *usagelimits.Service
	archiveService   *archive.Service
	creditGate       *creditgate.Gate

	forward forwardFunc
}

// NewHandler is the DI constructor.
func NewHandler(
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelhandler.ProviderHandler,
	usageTrackingSvc *usagetracking.Service,
	usageLimitSvc *usagelimits.Service,
	archiveService *archive.Service,
	creditGate *creditgate.Gate,
) *Handler {
	return &Handler{
		forwarder:        inferenceProvider,
		resolver:         providerHandler,
		usageTrackingSvc: usageTrackingSvc,
		usageLimitSvc:    usageLimitSvc,
		archiveService:   archiveService,
		creditGate:       creditGate,
	}
}

func (h *Handler) forwardPassthrough() forwardFunc {
	if h.forward != nil {
		return h.forward
	}
	return passthrough.Forward
}

// Transcribe handles POST /v1/audio/transcriptions.
// @Summary Transcribe audio
// @Description Forwards an OpenAI transcription request (multipart/form-data: `file`, `model`, optional `response_format` json|text, `stream`, `prompt`, `language`) to the provider that serves the requested model and relays its answer. Billed per second of audio. `response_format` srt and vtt are refused because they carry no usage.
// @Tags Audio API
// @Security BearerAuth
// @Accept multipart/form-data
// @Produce json
// @Param model formData string true "Catalog transcription model, e.g. gpt-transcribe"
// @Param file formData file true "Audio file (at most 25 MB)"
// @Success 200 {object} object "The provider's transcription"
// @Failure 400 {object} ErrorResponse "Missing or invalid form"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Failure 422 {object} ErrorResponse "The model is not priced per second of audio"
// @Failure 502 {object} ErrorResponse "The provider could not be reached"
// @Router /v1/audio/transcriptions [post]
func (h *Handler) Transcribe(c *gin.Context) {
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
	contentType, params, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if contentType != "multipart/form-data" {
		writeError(c, http.StatusBadRequest, "request body must be a multipart/form-data form", "invalid_request")
		return
	}
	boundary := params["boundary"]
	req, err := parseTranscriptionForm(raw, boundary)
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error(), "invalid_request")
		return
	}
	if req.Model == "" {
		writeError(c, http.StatusBadRequest, "model is required", "invalid_request")
		return
	}
	format := strings.ToLower(req.ResponseFormat)
	switch format {
	// json and text only: srt and vtt carry no usage, and gpt-transcribe
	// refuses verbose_json and diarized_json (verified live 2026-11-03).
	case "", "json", "text":
	default:
		writeError(c, http.StatusBadRequest, fmt.Sprintf("response_format %q is not served; use json or text", req.ResponseFormat), "unsupported_value")
		return
	}

	providerModel, provider, err := h.resolver.SelectProviderModelForModelPublicID(ctx, req.Model)
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		log.Error().Err(err).Str("model", req.Model).Msg("[audio] model resolution failed")
		writeError(c, http.StatusInternalServerError, "could not resolve the model", "internal_error")
		return
	}
	if err != nil || providerModel == nil || provider == nil {
		unknownmodel.Note(c, req.Model)
		writeError(c, http.StatusNotFound, fmt.Sprintf("model not found: %s", req.Model), "model_not_found")
		return
	}
	model := passthrough.CanonicalModelKey(req.Model, providerModel)
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)
	if upstream == "" {
		upstream = req.Model
	}
	if realtimeOnly(upstream) {
		writeError(c, http.StatusBadRequest, fmt.Sprintf("model %s transcribes only in a Realtime session (/v1/realtime?intent=transcription); use a file transcription model such as openai/gpt-transcribe", req.Model), "unsupported_value")
		return
	}
	limitSubject := usagelimitguard.ResolveSubject(ctx, c, h.usageLimitSvc, user.ID)
	// The audio goes to the provider as recorded: a guardrail policy cannot
	// screen it, so it is refused unless the policy allows unscreened voice.
	if guardrailhook.UnscreenedVoiceRefused(c, capturehook.OrgOf(c, limitSubject.OrganizationID)) {
		writeError(c, http.StatusForbidden, "this organization's guardrail policy cannot screen audio, so transcription is not available to it; an organization admin can allow unscreened voice on the policy", "guardrail_policy_unsupported")
		return
	}
	classification := billingroute.MustLookupProducer(billingroute.ProducerAudioTranscription)
	renderText := format == "text" && !req.Stream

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
		AudioSeconds:   max(req.MaxSeconds, 1),
		AudioUnbounded: unboundedReason(req),
		Archive:        passthrough.ArchiveHook(h.archiveService, c, user.ID, model, provider.DisplayName, "transcription"),
		RewriteBody: func(raw []byte, upstreamModel string) ([]byte, error) {
			out, err := passthrough.RewriteMultipartField(raw, boundary, "model", upstreamModel)
			if err != nil || !renderText {
				return out, err
			}
			return passthrough.RewriteMultipartField(out, boundary, "response_format", "json")
		},
		Screen: promptScreen(boundary, req),
	}
	if renderText {
		adm.Output = textFilter{}
	}
	handled, err := h.forwardPassthrough()(ctx, c, h.forwarder, provider, trafficlimit.TranscriptionPath,
		func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, user.ID, model,
				provider.DisplayName, status, usage, ids)
		}, adm)
	h.finish(c, handled, err)
}

// realtimeOnly reports whether an upstream model id is one OpenAI serves only
// over Realtime (gpt-live-transcribe, gpt-realtime-whisper, the gpt-realtime
// voice models): its file endpoint answers 404 "Invalid URL", so the request
// is refused here with a usable message instead (verified live 2026-11-03).
func realtimeOnly(upstream string) bool {
	id := strings.ToLower(upstream)
	if i := strings.LastIndex(id, "/"); i >= 0 {
		id = id[i+1:]
	}
	return strings.HasPrefix(id, "gpt-live-") || strings.HasPrefix(id, "gpt-realtime")
}

func (h *Handler) finish(c *gin.Context, handled bool, err error) {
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

// textFilter renders upstream's JSON transcription as OpenAI's `text`
// format: the transcript and a newline, text/plain.
type textFilter struct{}

func (textFilter) Body(status int, body []byte) (int, []byte) {
	if status < 200 || status > 299 {
		return status, body
	}
	var t struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(body, &t); err != nil || t.Text == nil {
		return status, body
	}
	return status, []byte(*t.Text + "\n")
}

func (textFilter) Stream(dst io.Writer) io.WriteCloser { return nopCloser{dst} }

func (textFilter) Unfilterable() (int, []byte, bool) { return 0, nil, false }

func (textFilter) ContentType() string { return "text/plain; charset=utf-8" }

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// unboundedReason is why a transcription has no duration bound, or "".
func unboundedReason(req transcriptionRequest) string {
	if req.MaxSeconds > 0 {
		return ""
	}
	return "the audio file's duration could not be read from its container (wav, flac, mp3, mp4/m4a, ogg " +
		"or webm), so its cost cannot be bounded before it is sent"
}

// promptScreen shows guardrails the form's prompt as the JSON object the
// screen reads, and splices a masked prompt back into the form.
func promptScreen(boundary string, req transcriptionRequest) func(raw []byte) ([]byte, func([]byte) ([]byte, error)) {
	return func(raw []byte) ([]byte, func([]byte) ([]byte, error)) {
		screenable, _ := json.Marshal(struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}{Model: req.Model, Prompt: req.Prompt})
		apply := func(screened []byte) ([]byte, error) {
			var out struct {
				Prompt string `json:"prompt"`
			}
			if err := json.Unmarshal(screened, &out); err != nil {
				return nil, fmt.Errorf("screened prompt is not readable: %w", err)
			}
			if out.Prompt == req.Prompt {
				return raw, nil
			}
			return passthrough.RewriteMultipartField(raw, boundary, "prompt", out.Prompt)
		}
		return screenable, apply
	}
}

// ErrorResponse is the OpenAI error envelope this handler writes for its own
// errors; provider errors are relayed as the provider sent them.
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
	case status >= 500:
		typ = "server_error"
	}
	var codePtr *string
	if code != "" {
		codePtr = &code
	}
	c.JSON(status, ErrorResponse{Error: ErrorBody{Message: message, Type: typ, Code: codePtr}})
}
