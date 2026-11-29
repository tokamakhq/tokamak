package refusaldialect

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRoutesFrom(t *testing.T) {
	cases := map[string]struct {
		in   []string
		want Routes
	}{
		"empty is all off":    {nil, Routes{}},
		"blank entries":       {[]string{"", " "}, Routes{}},
		"one route":           {[]string{"messages"}, Routes{Messages: true}},
		"case and whitespace": {[]string{" Chat ", "RESPONSES"}, Routes{Chat: true, Responses: true}},
		"all":                 {[]string{"all"}, Routes{Chat: true, Messages: true, Responses: true}},
	}
	for name, tc := range cases {
		if got := RoutesFrom(tc.in); got != tc.want {
			t.Errorf("%s: RoutesFrom(%q) = %+v, want %+v", name, tc.in, got, tc.want)
		}
	}
}

func TestForPath(t *testing.T) {
	all := Routes{Chat: true, Messages: true, Responses: true}
	cases := []struct {
		routes Routes
		path   string
		want   Dialect
	}{
		{all, "/v1/messages", Anthropic},
		{all, "/v1/messages/count_tokens", Anthropic},
		{all, "/v1/chat/completions", OpenAI},
		{all, "/v1/responses", OpenAI},
		{all, "/v1/responses/:response_id/cancel", OpenAI},
		// Not a frozen dialect route: System One is always flat, the Images
		// API always OpenAI (its clients are the OpenAI SDKs), switch or not.
		{all, "/v1/images/generations", OpenAI},
		{Routes{}, "/v1/images/edits", OpenAI},
		{all, "/v1/systemone", Flat},
		{all, "/v1/messagesx", Flat},
		{all, "", Flat},
		// Switched off: flat.
		{Routes{Chat: true}, "/v1/messages", Flat},
		{Routes{Messages: true}, "/v1/responses", Flat},
		{Routes{}, "/v1/chat/completions", Flat},
	}
	for _, tc := range cases {
		if got := ForPath(tc.routes, tc.path); got != tc.want {
			t.Errorf("ForPath(%+v, %q) = %d, want %d", tc.routes, tc.path, got, tc.want)
		}
	}
}

// The middleware decides from the REGISTERED route, so the same URL reaches the
// same dialect however the caller spells it, and an unmatched path is flat.
func TestMiddlewareUsesTheMatchedRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(Middleware(Routes{Messages: true}))
	var seen Dialect = 99
	engine.POST("/v1/messages", func(c *gin.Context) { seen = Of(c) })
	engine.POST("/v1/chat/completions", func(c *gin.Context) { seen = Of(c) })

	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if seen != Anthropic {
		t.Fatalf("messages: %d, want Anthropic", seen)
	}
	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if seen != Flat {
		t.Fatalf("chat is switched off: %d, want Flat", seen)
	}
	if Of(nil) != Flat {
		t.Fatal("a nil context is flat")
	}
}

func decode(t *testing.T, h gin.H) map[string]any {
	t.Helper()
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEnvelopeShapes(t *testing.T) {
	siblings := gin.H{"billing": gin.H{"code": "insufficient_credit"}}

	flat := decode(t, Envelope(Flat, 402, "insufficient_credit", "Add funds.", siblings))
	if flat["error"] != "insufficient_credit" || flat["message"] != "Add funds." || flat["billing"] == nil || len(flat) != 3 {
		t.Fatalf("flat envelope: %v", flat)
	}

	anth := decode(t, Envelope(Anthropic, 402, "insufficient_credit", "Add funds.", siblings))
	errObj, _ := anth["error"].(map[string]any)
	if anth["type"] != "error" || errObj["type"] != "billing_error" || errObj["message"] != "Add funds." ||
		errObj["code"] != "insufficient_credit" || anth["billing"] == nil || anth["message"] != nil {
		t.Fatalf("anthropic envelope: %v", anth)
	}

	oai := decode(t, Envelope(OpenAI, 402, "insufficient_credit", "Add funds.", siblings))
	errObj, _ = oai["error"].(map[string]any)
	if errObj["code"] != "insufficient_credit" || errObj["message"] != "Add funds." || errObj["type"] != "billing_error" ||
		oai["billing"] == nil || oai["type"] != nil || oai["message"] != nil {
		t.Fatalf("openai envelope: %v", oai)
	}
	if v, ok := errObj["param"]; !ok || v != nil {
		t.Fatalf("openai envelope carries param: null, got %v", errObj)
	}

	// The siblings map the caller passed is not mutated.
	if len(siblings) != 1 {
		t.Fatalf("siblings mutated: %v", siblings)
	}
}

// None of the OpenAI types is one Codex gives meaning to on a 429
// (usage_limit_reached, usage_not_included, insufficient_quota), so a dialect
// body cannot change how Codex classifies a refusal.
func TestOpenAITypesAreNotCodexQuotaTypes(t *testing.T) {
	for _, status := range []int{400, 401, 402, 403, 404, 413, 422, 429, 500, 503, 529} {
		switch OpenAIErrorType(status) {
		case "usage_limit_reached", "usage_not_included", "insufficient_quota":
			t.Fatalf("status %d maps to a Codex quota type", status)
		}
	}
	if AnthropicErrorType(529) != "overloaded_error" || AnthropicErrorType(503) != "api_error" ||
		AnthropicErrorType(422) != "invalid_request_error" || AnthropicErrorType(429) != "rate_limit_error" {
		t.Fatal("anthropic type table drifted")
	}
}
