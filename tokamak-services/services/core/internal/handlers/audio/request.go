package audio

import (
	"bytes"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"strings"
)

// maxTextField bounds one text part of the form.
const maxTextField = 64 << 10

// maxFileBytes is OpenAI's 25 MB upload limit, with room for a part header.
const maxFileBytes = 26 << 20

// transcriptionRequest is what bounds and routes a transcription: the form's
// model, response format and stream flag, the prompt (for guardrails), and an
// upper bound on the audio's duration.
type transcriptionRequest struct {
	Model          string
	ResponseFormat string
	Stream         bool
	Prompt         string
	FileBytes      int64
	// MaxSeconds is the duration bound: the container's stated duration,
	// rounded up, plus a second. Zero when the duration could not be read.
	MaxSeconds int64
}

// parseTranscriptionForm reads OpenAI's multipart transcription form with the
// Content-Type boundary. The body is not re-encoded; this only reads it.
func parseTranscriptionForm(raw []byte, boundary string) (transcriptionRequest, error) {
	if strings.TrimSpace(boundary) == "" {
		return transcriptionRequest{}, errors.New("multipart/form-data requires a boundary parameter")
	}
	reader := multipart.NewReader(bytes.NewReader(raw), boundary)
	var req transcriptionRequest
	seen := map[string]int{}
	files := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return transcriptionRequest{}, errors.New("request body must be a multipart/form-data form")
		}
		name := part.FormName()
		if part.FileName() != "" || name == "file" {
			files++
			file, err := io.ReadAll(io.LimitReader(part, maxFileBytes+1))
			_ = part.Close()
			if err != nil {
				return transcriptionRequest{}, errors.New("request body must be a multipart/form-data form")
			}
			req.FileBytes = int64(len(file))
			req.MaxSeconds = durationBound(file)
			continue
		}
		value, err := io.ReadAll(io.LimitReader(part, maxTextField+1))
		_ = part.Close()
		if err != nil || len(value) > maxTextField {
			return transcriptionRequest{}, errors.New("a text field of the form is too large")
		}
		seen[name]++
		v := strings.TrimSpace(string(value))
		switch name {
		case "model":
			req.Model = v
		case "response_format":
			req.ResponseFormat = v
		case "stream":
			req.Stream = strings.EqualFold(v, "true")
		case "prompt":
			req.Prompt = string(value)
		}
	}
	if files != 1 {
		return transcriptionRequest{}, errors.New("the form must carry exactly one file")
	}
	// Each of these decides how the request is routed, rendered or metered;
	// a provider reading the first copy and core the last would disagree.
	if seen["model"] > 1 || seen["response_format"] > 1 || seen["prompt"] > 1 || seen["stream"] > 1 {
		return transcriptionRequest{}, errors.New("the form names model, response_format, prompt or stream more than once")
	}
	return req, nil
}

// durationBound is an upper bound, in whole seconds, on the audio in file:
// its container's duration rounded up, plus a second for the provider's own
// rounding. Zero means the duration could not be read.
func durationBound(file []byte) int64 {
	d, ok := audioDuration(file)
	if !ok || d <= 0 || math.IsInf(d, 0) || math.IsNaN(d) {
		return 0
	}
	return int64(math.Ceil(d)) + 1
}
