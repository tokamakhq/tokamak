package trafficlimit

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"strings"
)

// TPM is a conservative reservation budget: UTF-8 bytes plus the largest
// declared output bound multiplied by n. No refunds or invented usage figures.
// Server-side history, external tools and multimodal inputs need a separate
// estimator; refuse those under a token policy instead of undercounting them.
func TokenReservation(raw []byte) int64 {
	return planTokenReservation(raw).For(raw)
}

// ReservationPlan is everything a token reservation reads from a body except
// its length and its multimodal markers. Traffic-guard
// plans once on the captured body; the passthrough forward then prices the
// body it actually sends, which differs from the captured one only by the
// model id and stream_options edits RewriteBody makes. Neither edit touches a
// field the plan reads (history, tools, the output bounds, n, questions), so
// Plan(raw).For(body) == TokenReservationForDialect(path, body), and the body
// is not decoded a second time. For re-checks the two per-body inputs, the
// byte length and the multimodal markers, on the body it is given.
type ReservationPlan struct {
	kind reservationKind
	// Chat/Messages/Responses: the largest declared output bound and n.
	maximum, choices int64
	// System One: twice the questions object's bytes, and the per-question
	// allowance.
	echo, allowance int64
	// Images: the image count, the per-image output allowance for the
	// requested quality, and the bytes of the body's text fields (an edit's
	// image parts are not text and are not reserved as tokens).
	images, perImage, text int64
}

type reservationKind uint8

const (
	unboundedPlan reservationKind = iota
	outputBoundPlan
	systemOnePlan
	imagesPlan
	// voicePlan is a transcription or a realtime session: neither spends
	// text-model tokens a TPM window could count up front (a realtime turn is
	// metered per turn by billing), so the request is bounded at zero tokens
	// and counted by request alone.
	voicePlan
)

// For is the reservation for body under this plan: -1 when unbounded.
func (p ReservationPlan) For(body []byte) int64 {
	switch p.kind {
	case voicePlan:
		return 0
	case outputBoundPlan:
		if hasMultimodalMarker(body) {
			return -1
		}
		if p.maximum > (1_000_000_000-int64(len(body)))/p.choices {
			return -1
		}
		return int64(len(body)) + p.maximum*p.choices
	case systemOnePlan:
		if hasMultimodalMarker(body) {
			return -1
		}
		if p.echo > 1_000_000_000-int64(len(body))-p.allowance {
			return -1
		}
		return int64(len(body)) + p.echo + p.allowance
	case imagesPlan:
		// Independent of body: the forward rewrites only the model id, and an
		// edit's body is mostly image bytes, which are not tokens.
		return p.text + p.images*p.perImage
	default:
		return -1
	}
}

// planTokenReservation is TokenReservation's reading of raw: every check that
// does not depend on the body's length or its multimodal markers. For applies
// those two, in the same order, so For(raw) is the old TokenReservation(raw).
func planTokenReservation(raw []byte) ReservationPlan {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return ReservationPlan{}
	}
	for _, field := range []string{"previous_response_id", "conversation"} {
		if value, ok := body[field]; ok && string(value) != "null" && string(value) != "[]" {
			return ReservationPlan{}
		}
	}
	if value, ok := body["tools"]; ok && string(value) != "null" {
		var tools []map[string]json.RawMessage
		if json.Unmarshal(value, &tools) != nil {
			return ReservationPlan{}
		}
		for _, tool := range tools {
			var kind string
			_ = json.Unmarshal(tool["type"], &kind)
			if kind != "" && kind != "function" && kind != "custom" {
				return ReservationPlan{}
			}
		}
	}
	var maximum int64
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if value, ok := body[field]; ok {
			var n int64
			if json.Unmarshal(value, &n) != nil || n <= 0 || n > 1_000_000_000 {
				return ReservationPlan{}
			}
			if n > maximum {
				maximum = n
			}
		}
	}
	if maximum == 0 {
		return ReservationPlan{}
	}
	choices := int64(1)
	if value, ok := body["n"]; ok {
		if json.Unmarshal(value, &choices) != nil || choices <= 0 || choices > 128 {
			return ReservationPlan{}
		}
	}
	return ReservationPlan{kind: outputBoundPlan, maximum: maximum, choices: choices}
}

// SystemOneTokenReservation is the TPM budget for a TypeSafe System One body
// (POST /v1/systemone). The dialect declares no max_tokens, so TokenReservation
// would refuse every request under a token policy — yet its output IS bounded
// by the request: each answer echoes the question's own option keys (choice
// probabilities) and level descriptions (score legend) at most once each,
// plus a type tag and a handful of numbers. The state is never echoed.
//
// The reservation is therefore the body's bytes plus twice the bytes of the
// questions object plus a fixed per-question allowance — derived from what
// the caller sent, never invented. A body without a non-empty questions
// object is not a System One request and stays unbounded (-1), as does one
// carrying any of the multimodal markers TokenReservation refuses (image_url,
// input_image, input_audio, document — the shared hasMultimodalMarker list):
// Jev is text-only and rejects them upstream, but a byte count is not an
// estimate of what a media block costs, so the same refusal applies here.
func SystemOneTokenReservation(raw []byte) int64 {
	return planSystemOneReservation(raw).For(raw)
}

func planSystemOneReservation(raw []byte) ReservationPlan {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return ReservationPlan{}
	}
	questionsRaw, ok := body["questions"]
	if !ok {
		return ReservationPlan{}
	}
	var questions map[string]json.RawMessage
	if json.Unmarshal(questionsRaw, &questions) != nil || len(questions) == 0 {
		return ReservationPlan{}
	}
	const perQuestion = 64
	return ReservationPlan{kind: systemOnePlan, echo: 2 * int64(len(questionsRaw)), allowance: perQuestion * int64(len(questions))}
}

// hasMultimodalMarker is the one list of body markers no byte-count estimator
// may reserve against, shared by every estimator so they cannot drift apart.
func hasMultimodalMarker(raw []byte) bool {
	for _, marker := range [][]byte{[]byte(`"image_url"`), []byte(`"input_image"`), []byte(`"input_audio"`), []byte(`"document"`)} {
		if bytes.Contains(raw, marker) {
			return true
		}
	}
	return false
}

// SystemOnePath is the upstream dialect suffix of a TypeSafe System One
// request; the inbound route is /v1 + this.
const SystemOnePath = "/systemone"

// ImagesGenerationsPath and ImagesEditsPath are the Images API's upstream
// suffixes; the inbound routes are /v1 + these.
const (
	ImagesGenerationsPath = "/images/generations"
	ImagesEditsPath       = "/images/edits"
)

// TranscriptionPath and RealtimePath are the voice dialects' upstream
// suffixes; the inbound routes are /v1 + these (and /v1/realtime/calls).
const (
	TranscriptionPath = "/audio/transcriptions"
	SpeechPath        = "/audio/speech"
	RealtimePath      = "/realtime"
)

// WebSearchPath and WebFetchPath are the web tools' routes (/v1 + these):
// one call to a search provider each, with no model tokens at all.
const (
	WebSearchPath = "/web_search"
	WebFetchPath  = "/web_fetch"
)

// IsWebToolPath reports a web search or web fetch route. Like a voice path it
// spends no text-model tokens, so TPM windows count it by request only.
func IsWebToolPath(path string) bool {
	p := strings.TrimRight(path, "/")
	return strings.HasSuffix(p, WebSearchPath) || strings.HasSuffix(p, WebFetchPath)
}

// IsVoicePath reports a transcription or realtime route or upstream path,
// which TPM windows count by request only (voicePlan).
func IsVoicePath(path string) bool {
	p := strings.TrimRight(path, "/")
	return strings.HasSuffix(p, TranscriptionPath) || strings.HasSuffix(p, SpeechPath) || strings.HasSuffix(p, RealtimePath) ||
		strings.HasSuffix(p, RealtimePath+"/calls")
}

// IsImagesPath reports whether a route or upstream path is an Images API
// request, which is bounded from its image count rather than a max_tokens.
func IsImagesPath(path string) bool {
	p := strings.TrimRight(path, "/")
	return strings.HasSuffix(p, ImagesGenerationsPath) || strings.HasSuffix(p, ImagesEditsPath)
}

// Estimator names which reservation estimator a path uses, so a plan made at
// one layer is only reused at another for the same estimator.
func Estimator(path string) string {
	switch {
	case IsSystemOnePath(path):
		return "systemone"
	case IsImagesPath(path):
		return "images"
	case IsVoicePath(path):
		return "voice"
	case IsWebToolPath(path):
		return "web"
	default:
		return "tokens"
	}
}

// ImageOutputTokens is the TPM allowance reserved per generated image for a
// requested quality. An image request declares no max_tokens, so without this
// every Images API request under a token policy was refused as unbounded.
//
// The figures are the largest per-image output-token counts OpenAI publishes
// for the GPT Image models (1024x1536 / 1536x1024: low 408, medium 1584, high
// 6240); the smaller sizes cost less, so these bound every size. An absent or
// `auto` quality reserves the high figure. Re-check against OpenAI's pricing
// page when a new image model joins the catalog.
func ImageOutputTokens(quality string) int64 {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "low":
		return 408
	case "medium":
		return 1584
	default:
		return 6240
	}
}

// ImagesTokenReservation is the TPM budget for an Images API body: the bytes
// of its text fields plus n × ImageOutputTokens(quality). boundary is the
// Content-Type header's multipart boundary for OpenAI's edits form and ""
// for the JSON generations body.
func ImagesTokenReservation(raw []byte, boundary string) int64 {
	return PlanImagesReservation(raw, boundary).For(raw)
}

// PlanImagesReservation is ImagesTokenReservation's plan, reusable for the
// rewritten body the forward sends (ReservationPlan).
func PlanImagesReservation(raw []byte, boundary string) ReservationPlan {
	var req ImageRequest
	var ok bool
	if boundary != "" {
		req, ok = ParseMultipartImageRequest(raw, boundary)
	} else {
		req, ok = ParseImageRequest(raw)
	}
	if !ok {
		return ReservationPlan{}
	}
	return ReservationPlan{kind: imagesPlan, images: req.N, perImage: ImageOutputTokens(req.Quality), text: req.TextBytes}
}

// ImageRequest is what an Images API body declares that bounds its cost: the
// model, the image count (1 when absent) and the requested quality, plus the
// bytes of its text fields for the input estimate.
type ImageRequest struct {
	Model     string
	N         int64
	Quality   string
	TextBytes int64
	// Prompt is the caller's prompt text, read so a multipart edit's prompt
	// can be screened by guardrails (the form itself is not JSON).
	Prompt string
	// Multipart reports OpenAI's multipart/form-data edits shape, whose
	// `model` field is rewritten in place rather than as JSON.
	Multipart bool
	// Stream reports a truthy `stream`. The Images API is forwarded and
	// settled as one JSON answer; a streamed one would carry no countable
	// data[] and the per_image charge would be lost, so the handler refuses it.
	Stream bool
}

// ParseImageRequest reads the JSON generations body. ok is false when the
// body is not a single JSON object or n is not a usable count (0 < n <= 128).
// OpenAI's multipart edits form is read by ParseMultipartImageRequest with
// the Content-Type boundary.
//
// THE JSON OBJECT IS WALKED KEY BY KEY, as passthrough's parseBodyShape is,
// and for the same reasons: keys are matched by Unicode case folding because
// encoding/json's own struct matching is, and `n` is the MAXIMUM over every
// occurrence because JSON does not forbid `{"n":10,"n":1}` and this layer
// cannot know whether the upstream keeps the first or the last. The count is
// what prices and reserves the request, so the only bound that holds for both
// readings is the larger one.
func ParseImageRequest(raw []byte) (ImageRequest, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	open, err := dec.Token()
	if err != nil {
		return ImageRequest{}, false
	}
	if d, ok := open.(json.Delim); !ok || d != '{' {
		return ImageRequest{}, false
	}
	req := ImageRequest{TextBytes: int64(len(raw))}
	var n int64
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ImageRequest{}, false
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return ImageRequest{}, false
		}
		switch {
		case strings.EqualFold(key, "n"):
			count, ok := imageCount(value)
			if !ok {
				return ImageRequest{}, false
			}
			if count > n {
				n = count
			}
		case strings.EqualFold(key, "model"):
			_ = json.Unmarshal(value, &req.Model)
		case strings.EqualFold(key, "quality"):
			_ = json.Unmarshal(value, &req.Quality)
		case strings.EqualFold(key, "prompt"):
			_ = json.Unmarshal(value, &req.Prompt)
		case strings.EqualFold(key, "stream"):
			req.Stream = req.Stream || bytes.Equal(bytes.TrimSpace(value), []byte("true"))
		}
	}
	if closing, err := dec.Token(); err != nil {
		return ImageRequest{}, false
	} else if d, ok := closing.(json.Delim); !ok || d != '}' {
		return ImageRequest{}, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return ImageRequest{}, false
	}
	if n == 0 {
		n = 1
	}
	req.N = n
	return req, true
}

// imageCount reads one `n` value. Absent or null is "not declared" (0, true);
// a quoted value, a non-integer or a count outside 1–128 is unreadable, which
// the caller refuses rather than guesses at.
func imageCount(value json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, true
	}
	if trimmed[0] == '"' {
		return 0, false
	}
	var count int64
	if json.Unmarshal(trimmed, &count) != nil || count <= 0 || count > 128 {
		return 0, false
	}
	return count, true
}

// MaxMultipartTextBytes bounds one text field of the edits form. A prompt is
// a sentence or a paragraph; anything near this is not one, and a field read
// only up to a cutoff would be screened and bounded only up to that cutoff.
const MaxMultipartTextBytes = 1 << 20

// ParseMultipartImageRequest reads OpenAI's multipart/form-data edits body
// with the boundary the Content-Type header declared — the one the upstream
// will parse with. The body's own first line is never consulted: a form whose
// preamble carries a different delimiter would otherwise be read here under
// one boundary and upstream under another. File parts (the images and the
// mask) count no text. ok is false for a form with no parts, an n outside
// 1–128, a text part longer than MaxMultipartTextBytes, or more than one
// `model`, `prompt` or `quality` part: the rewrite and the guardrail screen
// act on ONE value, and an upstream that reads the other part (Go's
// FormValue takes the first, others the last) would be served a model that
// was never priced, a prompt that was never screened or a quality that was
// never reserved for. `n` is the maximum over its parts, as for JSON.
func ParseMultipartImageRequest(raw []byte, boundary string) (ImageRequest, bool) {
	if strings.TrimSpace(boundary) == "" {
		return ImageRequest{}, false
	}
	reader := multipart.NewReader(bytes.NewReader(raw), boundary)
	req := ImageRequest{Multipart: true}
	parts := 0
	seen := map[string]int{}
	var n int64
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ImageRequest{}, false
		}
		parts++
		if part.FileName() != "" {
			_ = part.Close()
			continue
		}
		value, err := io.ReadAll(io.LimitReader(part, MaxMultipartTextBytes+1))
		_ = part.Close()
		if err != nil || len(value) > MaxMultipartTextBytes {
			// A text field this layer could not read in full is one it
			// cannot screen or bound in full.
			return ImageRequest{}, false
		}
		req.TextBytes += int64(len(value))
		seen[part.FormName()]++
		switch part.FormName() {
		case "n":
			count, ok := imageCount(bytes.TrimSpace(value))
			if !ok || count == 0 {
				return ImageRequest{}, false
			}
			if count > n {
				n = count
			}
		case "quality":
			req.Quality = string(bytes.TrimSpace(value))
		case "model":
			req.Model = strings.TrimSpace(string(value))
		case "prompt":
			req.Prompt = string(value)
		case "stream":
			req.Stream = req.Stream || strings.EqualFold(strings.TrimSpace(string(value)), "true")
		}
	}
	// No parts is not a form; a second model, prompt or quality part is a
	// form whose single rewritten, screened or reserved value an upstream
	// might not be the one to read.
	if parts == 0 || seen["model"] > 1 || seen["prompt"] > 1 || seen["quality"] > 1 {
		return ImageRequest{}, false
	}
	if n == 0 {
		n = 1
	}
	req.N = n
	return req, true
}

// TokenReservationForDialect picks the estimator for a route or upstream
// path. It is the ONE dispatch point: the traffic guard (inbound
// /v1/systemone) and the passthrough capacity reservation (upstream
// /systemone) both go through it, so a dialect that needs its own estimator
// cannot be bounded at one layer and refused at the other.
func TokenReservationForDialect(path string, raw []byte) int64 {
	return PlanReservation(path, raw).For(raw)
}

// IsSystemOnePath reports which estimator a route or upstream path uses.
func IsSystemOnePath(path string) bool {
	return strings.HasSuffix(strings.TrimRight(path, "/"), SystemOnePath)
}

// PlanReservation is TokenReservationForDialect's parse of raw, reusable for
// a rewritten copy of it (ReservationPlan).
func PlanReservation(path string, raw []byte) ReservationPlan {
	switch {
	case IsSystemOnePath(path):
		return planSystemOneReservation(raw)
	case IsImagesPath(path):
		// Header-less callers see the JSON shape only; the multipart edits
		// form needs its Content-Type boundary (PlanImagesReservation).
		return PlanImagesReservation(raw, "")
	case IsVoicePath(path), IsWebToolPath(path):
		return ReservationPlan{kind: voicePlan}
	default:
		return planTokenReservation(raw)
	}
}
