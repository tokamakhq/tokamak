package guardrailadmin

import (
	"encoding/json"
	"net/http"
	"testing"

	"tokamak/core/internal/domain/guardrail/guardrailtest"
)

// allow_unscreened_voice is written, read back and, being a full replace, a
// PUT that omits it turns it off.
func TestPolicyCarriesAllowUnscreenedVoice(t *testing.T) {
	r, _ := newRouter(guardrailtest.Features{1: true})
	rec := call(r, http.MethodPost, "/guardrails", `{"name":"voice","is_default":true,"allow_unscreened_voice":true,"rules":[{"id":"s","type":"secrets","stage":"both","action":"mask","enabled":true}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID                   string `json:"id"`
			Version              int    `json:"version"`
			AllowUnscreenedVoice bool   `json:"allow_unscreened_voice"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || !created.Data.AllowUnscreenedVoice {
		t.Fatalf("create should keep the flag: %v %s", err, rec.Body.String())
	}

	rec = call(r, http.MethodPut, "/guardrails/"+created.Data.ID, `{"name":"voice","is_default":true,"version":1,"rules":[{"id":"s","type":"secrets","stage":"both","action":"mask","enabled":true}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	var updated struct {
		Data struct {
			AllowUnscreenedVoice bool `json:"allow_unscreened_voice"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil || updated.Data.AllowUnscreenedVoice {
		t.Fatalf("an update that omits the flag turns it off: %v %s", err, rec.Body.String())
	}
}
