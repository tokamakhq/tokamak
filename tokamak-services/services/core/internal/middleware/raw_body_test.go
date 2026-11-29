package middlewares

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func newPostContext(body string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec
}

// TestCaptureRawBody_LeavesBindingWorking is the critical property: capturing
// must not consume the body. If it did, every endpoint would start failing to
// parse its own request.
func TestCaptureRawBody_LeavesBindingWorking(t *testing.T) {
	const body = `{"model":"tokamak-1-preview","unknown_field":{"a":1}}`
	c, _ := newPostContext(body)

	CaptureRawBody(c)

	raw, ok := RawBody(c)
	if !ok {
		t.Fatal("expected the raw body to be captured")
	}
	if string(raw) != body {
		t.Fatalf("captured body differs.\n got: %s\nwant: %s", raw, body)
	}

	var parsed map[string]any
	if err := c.ShouldBindJSON(&parsed); err != nil {
		t.Fatalf("binding after capture must still work, got: %v", err)
	}
	if parsed["model"] != "tokamak-1-preview" {
		t.Fatalf("unexpected parse result: %+v", parsed)
	}
}

// TestCaptureRawBody_PreservesFieldsBindingWouldDrop shows why byte capture is
// required at all: re-marshalling a struct that does not declare a field loses
// it, while the captured bytes keep it.
func TestCaptureRawBody_PreservesFieldsBindingWouldDrop(t *testing.T) {
	const body = `{"model":"m","some_future_field":{"nested":[1,2,3]}}`
	c, _ := newPostContext(body)
	CaptureRawBody(c)

	type narrowStruct struct {
		Model string `json:"model"`
	}
	var narrow narrowStruct
	if err := c.ShouldBindJSON(&narrow); err != nil {
		t.Fatalf("bind: %v", err)
	}
	remarshalled, _ := json.Marshal(narrow)
	if strings.Contains(string(remarshalled), "some_future_field") {
		t.Fatal("test premise wrong: the narrow struct should drop the field")
	}

	raw, ok := RawBody(c)
	if !ok || !strings.Contains(string(raw), "some_future_field") {
		t.Fatalf("raw capture must retain the undeclared field, got: %s", raw)
	}
}

// TestRawBody_NotCapturedWithoutMiddleware keeps the contract explicit: a route
// that forgets CaptureRawBody must report false, not an empty body that would
// be forwarded as a zero-length request.
func TestRawBody_NotCapturedWithoutMiddleware(t *testing.T) {
	c, _ := newPostContext(`{"model":"m"}`)
	if _, ok := RawBody(c); ok {
		t.Fatal("expected ok=false when CaptureRawBody was never called")
	}
}

// TestCaptureRawBody_OversizeBodyIsNotCaptured proves the cap fails closed:
// too large means "no passthrough", never a truncated forward.
func TestCaptureRawBody_OversizeBodyIsNotCaptured(t *testing.T) {
	c, _ := newPostContext("")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(strings.Repeat("x", MaxRawBodyBytes+10)))

	CaptureRawBody(c)

	if _, ok := RawBody(c); ok {
		t.Fatal("a body past MaxRawBodyBytes must not be captured — a truncated forward would corrupt the request")
	}
}

// TestCaptureRawBody_EmptyBody covers GET-shaped calls.
func TestCaptureRawBody_EmptyBody(t *testing.T) {
	c, _ := newPostContext("")
	CaptureRawBody(c)
	if _, ok := RawBody(c); ok {
		t.Fatal("expected ok=false for an empty body")
	}
}
