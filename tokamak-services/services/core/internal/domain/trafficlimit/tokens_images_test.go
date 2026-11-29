package trafficlimit

import (
	"bytes"
	"mime/multipart"
	"testing"
)

// An Images API body declares no max_tokens, so the token-bound estimator
// refuses it; the images estimator bounds it from the image count and the
// requested quality instead, at both layers (the inbound route and the
// upstream suffix).
func TestImagesTokenReservation_BoundsFromTheImageCount(t *testing.T) {
	body := []byte(`{"model":"openai/gpt-image-2","prompt":"a lighthouse at blue hour","n":2,"quality":"medium"}`)
	want := int64(len(body)) + 2*ImageOutputTokens("medium")
	for _, path := range []string{"/v1/images/generations", ImagesGenerationsPath, "/v1/images/edits", ImagesEditsPath} {
		if got := TokenReservationForDialect(path, body); got != want {
			t.Fatalf("%s: got %d want %d", path, got, want)
		}
	}
	if TokenReservation(body) != -1 {
		t.Fatal("the token-bound estimator must still refuse an image body; only the images dispatch bounds it")
	}
	// Absent n and quality: one image at the high figure.
	one := []byte(`{"model":"m","prompt":"p"}`)
	if got := ImagesTokenReservation(one, ""); got != int64(len(one))+ImageOutputTokens("") {
		t.Fatalf("defaults: got %d", got)
	}
	if ImageOutputTokens("low") >= ImageOutputTokens("medium") || ImageOutputTokens("medium") >= ImageOutputTokens("high") || ImageOutputTokens("auto") != ImageOutputTokens("high") {
		t.Fatal("quality figures must be ordered, with auto reserving the high figure")
	}
	// The plan does not depend on the body it is applied to: the forward
	// rewrites only the model id.
	plan := PlanReservation("/v1/images/generations", body)
	if plan.For(body) != plan.For([]byte(`{"model":"gpt-image-2","prompt":"a lighthouse at blue hour","n":2,"quality":"medium"}`)) {
		t.Fatal("the images plan must give the same figure for the rewritten body")
	}
}

func TestImagesTokenReservation_RefusesWhatItCannotBound(t *testing.T) {
	for _, raw := range []string{`{"model":"m","n":0}`, `{"model":"m","n":"two"}`, `{"model":"m","n":129}`, `not json`, ``} {
		if got := ImagesTokenReservation([]byte(raw), ""); got != -1 {
			t.Fatalf("%q: got %d, want unbounded", raw, got)
		}
	}
}

func TestParseImageRequest_ReadsTheMultipartEditsForm(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, _ := w.CreateFormFile("image[]", "in.png")
	_, _ = part.Write(bytes.Repeat([]byte{0xff}, 50_000))
	_ = w.WriteField("model", "openai/gpt-image-2")
	_ = w.WriteField("prompt", "replace the sky")
	_ = w.WriteField("n", "3")
	_ = w.WriteField("quality", "low")
	_ = w.Close()
	raw := buf.Bytes()

	req, ok := ParseMultipartImageRequest(raw, w.Boundary())
	if !ok || !req.Multipart || req.Model != "openai/gpt-image-2" || req.N != 3 || req.Quality != "low" || req.Prompt != "replace the sky" {
		t.Fatalf("parsed %+v ok=%v", req, ok)
	}
	if want := int64(len("openai/gpt-image-2") + len("replace the sky") + len("3") + len("low")); req.TextBytes != want {
		t.Fatalf("text bytes exclude the image: got %d want %d", req.TextBytes, want)
	}
	if got := ImagesTokenReservation(raw, w.Boundary()); got != req.TextBytes+3*ImageOutputTokens("low") {
		t.Fatalf("multipart reservation: got %d", got)
	}
	// The boundary is the header's, never the body's: a preamble carrying a
	// different delimiter changes nothing, and the wrong boundary reads no form.
	withPreamble := append([]byte("--decoy\r\nContent-Disposition: form-data; name=\"n\"\r\n\r\n99\r\n"), raw...)
	if got, ok := ParseMultipartImageRequest(withPreamble, w.Boundary()); !ok || got.N != 3 {
		t.Fatalf("preamble must be ignored under the header boundary: %+v ok=%v", got, ok)
	}
	if _, ok := ParseMultipartImageRequest(withPreamble, "decoy"); ok {
		t.Fatal("the body's own first line is not a boundary this layer honours")
	}
	if ImagesTokenReservation(raw, "") != -1 {
		t.Fatal("a multipart body without its header boundary is unbounded, never guessed from its first line")
	}
	if Estimator("/v1/images/edits") != "images" || Estimator("/v1/systemone") != "systemone" || Estimator("/v1/chat/completions") != "tokens" {
		t.Fatal("estimator names")
	}
}

// `n` is what prices and reserves an image request, so the parser keeps the
// MAXIMUM over duplicate and case-variant keys (an upstream may read either),
// reads `stream`, and refuses a multipart form with two model parts (the
// rewrite could leave an upstream on a model that was never priced).
func TestParseImageRequest_TakesTheLargestCountAndRefusesAmbiguousForms(t *testing.T) {
	req, ok := ParseImageRequest([]byte(`{"model":"m","prompt":"p","n":1,"N":10,"n":3}`))
	if !ok || req.N != 10 {
		t.Fatalf("duplicate/case-variant n: got %+v ok=%v, want the maximum 10", req, ok)
	}
	if req, ok := ParseImageRequest([]byte(`{"model":"m","prompt":"p","n":10,"n":"1"}`)); ok {
		t.Fatalf("a quoted n is unreadable, got %+v", req)
	}
	if req, ok := ParseImageRequest([]byte(`{"model":"m","prompt":"p","Stream":true}`)); !ok || !req.Stream {
		t.Fatalf("stream must be read case-insensitively, got %+v ok=%v", req, ok)
	}
	if req, _ := ParseImageRequest([]byte(`{"model":"m","stream":false}`)); req.Stream {
		t.Fatal("stream:false is not streaming")
	}
	if _, ok := ParseImageRequest([]byte(`{"model":"m"} trailing`)); ok {
		t.Fatal("trailing content is not a single JSON object")
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("model", "openai/gpt-image-2")
	_ = w.WriteField("prompt", "p")
	_ = w.WriteField("n", "2")
	_ = w.WriteField("n", "4")
	_ = w.WriteField("stream", "true")
	_ = w.Close()
	req, ok = ParseMultipartImageRequest(buf.Bytes(), w.Boundary())
	if !ok || req.N != 4 || !req.Stream || req.Model != "openai/gpt-image-2" {
		t.Fatalf("multipart: got %+v ok=%v", req, ok)
	}

	buf.Reset()
	w = multipart.NewWriter(&buf)
	_ = w.WriteField("model", "openai/gpt-image-2")
	_ = w.WriteField("prompt", "p")
	_ = w.WriteField("model", "ghost")
	_ = w.Close()
	if req, ok := ParseMultipartImageRequest(buf.Bytes(), w.Boundary()); ok {
		t.Fatalf("two model parts must be refused, got %+v", req)
	}

	// The same for prompt (the screen sees one value) and quality (the
	// reservation uses one value); an upstream may read the other part.
	for _, dup := range []string{"prompt", "quality"} {
		buf.Reset()
		w = multipart.NewWriter(&buf)
		_ = w.WriteField("model", "openai/gpt-image-2")
		_ = w.WriteField(dup, "first")
		_ = w.WriteField(dup, "second")
		_ = w.Close()
		if req, ok := ParseMultipartImageRequest(buf.Bytes(), w.Boundary()); ok {
			t.Fatalf("two %s parts must be refused, got %+v", dup, req)
		}
	}
	// A text part past the read limit is screened and bounded only up to the
	// cutoff, so it is refused rather than partly read.
	buf.Reset()
	w = multipart.NewWriter(&buf)
	_ = w.WriteField("model", "openai/gpt-image-2")
	_ = w.WriteField("prompt", string(bytes.Repeat([]byte("p"), MaxMultipartTextBytes+1)))
	_ = w.Close()
	if req, ok := ParseMultipartImageRequest(buf.Bytes(), w.Boundary()); ok {
		t.Fatalf("an oversize prompt part must be refused, got N=%d text=%d", req.N, req.TextBytes)
	}
}
