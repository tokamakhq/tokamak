package trafficlimit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The reservation plan against the estimators it was
// factored out of. TokenReservation and SystemOneTokenReservation must give
// exactly the old figures, and a plan made on one body must price a rewrite
// of it (a different model id, an added stream_options) exactly as a fresh
// estimate of the rewrite would.

// ── the pre-change estimators, verbatim but for their names ────────────────

func legacyTokenReservation(raw []byte) int64 {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return -1
	}
	for _, field := range []string{"previous_response_id", "conversation"} {
		if value, ok := body[field]; ok && string(value) != "null" && string(value) != "[]" {
			return -1
		}
	}
	if hasMultimodalMarker(raw) {
		return -1
	}
	if value, ok := body["tools"]; ok && string(value) != "null" {
		var tools []map[string]json.RawMessage
		if json.Unmarshal(value, &tools) != nil {
			return -1
		}
		for _, tool := range tools {
			var kind string
			_ = json.Unmarshal(tool["type"], &kind)
			if kind != "" && kind != "function" && kind != "custom" {
				return -1
			}
		}
	}
	var maximum int64
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if value, ok := body[field]; ok {
			var n int64
			if json.Unmarshal(value, &n) != nil || n <= 0 || n > 1_000_000_000 {
				return -1
			}
			if n > maximum {
				maximum = n
			}
		}
	}
	if maximum == 0 {
		return -1
	}
	choices := int64(1)
	if value, ok := body["n"]; ok {
		if json.Unmarshal(value, &choices) != nil || choices <= 0 || choices > 128 {
			return -1
		}
	}
	if maximum > (1_000_000_000-int64(len(raw)))/choices {
		return -1
	}
	return int64(len(raw)) + maximum*choices
}
func legacySystemOneTokenReservation(raw []byte) int64 {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return -1
	}
	if hasMultimodalMarker(raw) {
		return -1
	}
	questionsRaw, ok := body["questions"]
	if !ok {
		return -1
	}
	var questions map[string]json.RawMessage
	if json.Unmarshal(questionsRaw, &questions) != nil || len(questions) == 0 {
		return -1
	}
	const perQuestion = 64
	echo := 2 * int64(len(questionsRaw))
	allowance := perQuestion * int64(len(questions))
	if echo > 1_000_000_000-int64(len(raw))-allowance {
		return -1
	}
	return int64(len(raw)) + echo + allowance
}

func reservationCorpus(t testing.TB) []string {
	bodies := []string{
		``, `{}`, `[]`, `null`, `not json`,
		`{"max_tokens":100}`, `{"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
		`{"max_tokens":0}`, `{"max_tokens":-1}`, `{"max_tokens":1.5}`, `{"max_tokens":"100"}`, `{"max_tokens":1000000001}`,
		`{"max_tokens":100,"max_completion_tokens":900,"max_output_tokens":5}`,
		`{"max_tokens":100,"n":3}`, `{"max_tokens":100,"n":0}`, `{"max_tokens":100,"n":129}`, `{"max_tokens":100,"n":"2"}`,
		`{"max_tokens":999999999,"n":2}`, `{"max_tokens":500000000,"n":2}`, `{"max_tokens":499999990,"n":2}`,
		`{"max_tokens":100,"previous_response_id":"r"}`, `{"max_tokens":100,"previous_response_id":null}`,
		`{"max_tokens":100,"conversation":[]}`, `{"max_tokens":100,"conversation":"c"}`,
		`{"max_tokens":100,"tools":[{"type":"function"}]}`, `{"max_tokens":100,"tools":[{"type":"web_search"}]}`,
		`{"max_tokens":100,"tools":[{"type":"custom"},{}]}`, `{"max_tokens":100,"tools":"x"}`, `{"max_tokens":100,"tools":null}`,
		`{"max_tokens":100,"tools":[{"type":5}]}`, `{"max_tokens":100,"tools":[null]}`,
		`{"max_tokens":100,"messages":[{"type":"image_url"}]}`, `{"max_output_tokens":64,"input":[{"type":"input_image"}]}`,
		`{"max_tokens":100,"max_tokens":50}`, `{"max_tokens":100} trailing`,
		`{"model":"a","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"x"}]}`,
		`{"model":"a","stream":true,"stream_options":{"include_usage":false},"max_tokens":16}`,
		`{"questions":{"q1":{"options":{"a":1}}},"state":{}}`, `{"questions":{}}`, `{"questions":[]}`, `{"questions":"x"}`,
		`{"questions":{"q":1},"x":"document"}`,
	}
	if dir := os.Getenv("TOKAMAK_SCOPE_CORPUS_DIR"); dir != "" {
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(path, ".json") {
				if raw, err := os.ReadFile(path); err == nil {
					bodies = append(bodies, string(raw))
				}
			}
			return nil
		})
	}
	return bodies
}

// rewrite stands in for passthrough.RewriteBody's two edits (that package
// imports this one): the model id replaced and stream_options set, both at
// the top level. The equivalence only needs "a top-level edit to model and
// stream_options", which is what RewriteBody makes.
func rewrite(raw []byte, model string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	m["model"], _ = json.Marshal(model)
	m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	out, _ := json.Marshal(m)
	return out
}

func TestReservationMatchesTheOldEstimators(t *testing.T) {
	for _, body := range reservationCorpus(t) {
		raw := []byte(body)
		if got, want := TokenReservation(raw), legacyTokenReservation(raw); got != want {
			t.Errorf("TokenReservation(%.80q) = %d, old %d", body, got, want)
		}
		if got, want := SystemOneTokenReservation(raw), legacySystemOneTokenReservation(raw); got != want {
			t.Errorf("SystemOneTokenReservation(%.80q) = %d, old %d", body, got, want)
		}
	}
}

func TestPlanPricesARewriteLikeAFreshEstimate(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/chat/completions", "/messages", "/responses", "/v1/systemone", "/systemone"} {
		for _, body := range reservationCorpus(t) {
			raw := []byte(body)
			plan := PlanReservation(path, raw)
			if got, want := plan.For(raw), TokenReservationForDialect(path, raw); got != want {
				t.Errorf("%s: plan on raw %.60q = %d, direct %d", path, body, got, want)
			}
			for _, model := range []string{"m", "document", strings.Repeat("long-model-", 40), `we"ird`} {
				rewritten := rewrite(raw, model)
				if got, want := plan.For(rewritten), TokenReservationForDialect(path, rewritten); got != want {
					t.Errorf("%s: plan(raw).For(rewrite %q of %.60q) = %d, fresh estimate %d", path, model, body, got, want)
				}
			}
		}
	}
}

func FuzzReservationMatchesTheOldEstimators(f *testing.F) {
	for _, body := range reservationCorpus(f) {
		if len(body) < 64<<10 {
			f.Add([]byte(body))
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if got, want := TokenReservation(raw), legacyTokenReservation(raw); got != want {
			t.Fatalf("TokenReservation = %d, old %d", got, want)
		}
		if got, want := SystemOneTokenReservation(raw), legacySystemOneTokenReservation(raw); got != want {
			t.Fatalf("SystemOneTokenReservation = %d, old %d", got, want)
		}
	})
}
