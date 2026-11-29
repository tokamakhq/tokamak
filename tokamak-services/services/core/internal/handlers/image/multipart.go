package image

import (
	"encoding/json"
	"fmt"

	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/handlers/passthrough"
)

// rewriteMultipartModel replaces the value of the `model` field in OpenAI's
// multipart/form-data edits body with the provider's own model id, in place.
//
// It is the multipart counterpart of passthrough.RewriteBody's `model` edit,
// and it keeps the same promise: every other byte of the form — the image
// parts, the mask, the boundary, the part order, the headers — goes out as the
// caller sent it. The form is not decoded and re-encoded (which would change
// the boundary and the part headers); the model part's value bytes are
// spliced.
//
// boundary is the Content-Type header's, the one the upstream parses with;
// the body's own first line is never consulted.
func rewriteMultipartModel(raw []byte, boundary, upstream string) ([]byte, error) {
	return passthrough.RewriteMultipartField(raw, boundary, "model", upstream)
}

// multipartScreen is the guardrail projection of an edits form
// (passthrough.Admission.Screen). Guardrails read JSON, and the form is not
// JSON, so the prompt is screened as the JSON object it would have been on
// /images/generations — `{"model": …, "prompt": …}` — and a masked or
// cloaked prompt is spliced back into the form's `prompt` part. A block is
// written by the hook itself, exactly as for a JSON body.
func multipartScreen(boundary string, req trafficlimit.ImageRequest) func(raw []byte) ([]byte, func([]byte) ([]byte, error)) {
	return func(raw []byte) ([]byte, func([]byte) ([]byte, error)) {
		screenable, err := json.Marshal(struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}{Model: req.Model, Prompt: req.Prompt})
		if err != nil {
			screenable = nil
		}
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
