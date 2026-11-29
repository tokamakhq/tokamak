package image

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/infra/inference"
)

var janRouter = &domainmodel.Provider{ID: 11, PublicID: "prov_jan", DisplayName: "Jan Router", Active: true, BaseURL: "https://router.example/v1"}

var gptImage = &domainmodel.ProviderModel{ID: 1, ModelPublicID: "openai/gpt-image-2", ProviderOriginalModelID: "gpt-image-2"}

// catalogResolver knows one model under its catalog id and one alias of it.
type catalogResolver struct{ alias string }

func (r *catalogResolver) SelectProviderModelForModelPublicID(ctx context.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if model == gptImage.ModelPublicID || (r.alias != "" && model == r.alias) {
		return gptImage, janRouter, nil
	}
	return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "no such model", nil, "test-not-found")
}

// recordingForwarder keeps the forward it was handed and answers like the
// Images API does: a JSON body with the images and a usage block.
type recordingForwarder struct {
	got    inference.PassthroughRequest
	answer string
}

func (f *recordingForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	f.got = req
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(f.answer))
	return http.StatusOK, &inference.PassthroughUsage{Found: true, Images: 1, PromptTokens: 31, CompletionTokens: 4160}, nil
}

func newCtx(method, target, contentType string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, target, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", contentType)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser},
	})
	contract.SetAppUser(c, &contract.AppUser{ID: 7})
	return c, rec
}

// capturing wraps the real forward so a test can see the Admission it was
// handed as well as what reached the forwarder.
func capturing(into *passthrough.Admission) forwardFunc {
	return func(ctx context.Context, c *gin.Context, f passthrough.Forwarder, p *domainmodel.Provider, path string, rec passthrough.UsageRecorder, adm passthrough.Admission) (bool, error) {
		*into = adm
		return passthrough.Forward(ctx, c, f, p, path, rec, adm)
	}
}

func TestGenerate_ForwardsByteForByteWithTheProviderModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{answer: `{"created":1,"data":[{"b64_json":"QUJD"}],"usage":{"input_tokens":31,"output_tokens":4160}}`}
	var adm passthrough.Admission
	h := &ImageHandler{forwarder: fwd, resolver: &catalogResolver{}, imagesCap: 10, forward: capturing(&adm)}

	body := `{"model":"openai/gpt-image-2","prompt":"a lighthouse","size":"1024x1024","quality":"high","n":2,"background":"transparent"}`
	c, rec := newCtx(http.MethodPost, "/v1/images/generations", "application/json", []byte(body))
	h.Generate(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if want := `{"model":"gpt-image-2","prompt":"a lighthouse","size":"1024x1024","quality":"high","n":2,"background":"transparent"}`; string(fwd.got.Body) != want {
		t.Fatalf("only the model may change:\n got %s\nwant %s", fwd.got.Body, want)
	}
	if fwd.got.Path != "/images/generations" || fwd.got.Model != "gpt-image-2" || fwd.got.Provider != janRouter {
		t.Fatalf("forwarded to the wrong place: path=%s model=%s provider=%v", fwd.got.Path, fwd.got.Model, fwd.got.Provider)
	}
	if rec.Body.String() != fwd.answer {
		t.Fatalf("the provider's answer must be relayed unchanged, got %s", rec.Body.String())
	}
	if adm.Images != 2 || adm.ImagesCap != 10 || adm.ModelKey != "openai/gpt-image-2" || adm.UpstreamModel != "gpt-image-2" || adm.Source != usageSource {
		t.Fatalf("admission: %+v", adm)
	}
	if adm.Classification == nil || adm.Classification.Producer != billingroute.ProducerImageGeneration {
		t.Fatalf("admitted under the wrong producer: %+v", adm.Classification)
	}
	if adm.RewriteBody != nil {
		t.Fatal("a JSON body takes the ordinary model rewrite")
	}
}

func TestGenerate_AnAliasIsAdmittedUnderTheCatalogID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{answer: `{"created":1,"data":[]}`}
	var adm passthrough.Admission
	h := &ImageHandler{forwarder: fwd, resolver: &catalogResolver{alias: "openai/gpt-image-2[hd]"}, forward: capturing(&adm)}
	c, rec := newCtx(http.MethodPost, "/v1/images/generations", "application/json", []byte(`{"model":"openai/gpt-image-2[hd]","prompt":"x"}`))
	h.Generate(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if adm.ModelKey != "openai/gpt-image-2" || string(fwd.got.Body) != `{"model":"gpt-image-2","prompt":"x"}` {
		t.Fatalf("alias must be recorded under the catalog id and sent as the provider's id: key=%s body=%s", adm.ModelKey, fwd.got.Body)
	}
	if adm.Images != 1 {
		t.Fatalf("an absent n is one image, got %d", adm.Images)
	}
}

func TestGenerate_RequestErrorsAreOpenAIShaped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, tc := range map[string]struct {
		contentType, body string
		status            int
		code              string
	}{
		"unknown model":    {"application/json", `{"model":"ghost","prompt":"x"}`, http.StatusNotFound, "model_not_found"},
		"no model":         {"application/json", `{"prompt":"x"}`, http.StatusBadRequest, "invalid_request"},
		"n not a count":    {"application/json", `{"model":"openai/gpt-image-2","prompt":"x","n":"two"}`, http.StatusBadRequest, "invalid_request"},
		"not json":         {"text/plain", `model=openai/gpt-image-2`, http.StatusBadRequest, "invalid_request"},
		"stream":           {"application/json", `{"model":"openai/gpt-image-2","prompt":"x","stream":true}`, http.StatusBadRequest, "invalid_request"},
		"multipart no n>0": {"multipart/form-data; boundary=x", "--x\r\nContent-Disposition: form-data; name=\"n\"\r\n\r\n0\r\n--x--\r\n", http.StatusBadRequest, "invalid_request"},
	} {
		fwd := &recordingForwarder{}
		h := &ImageHandler{forwarder: fwd, resolver: &catalogResolver{}}
		c, rec := newCtx(http.MethodPost, "/v1/images/generations", tc.contentType, []byte(tc.body))
		h.Generate(c)
		if rec.Code != tc.status {
			t.Fatalf("%s: status %d body %s", name, rec.Code, rec.Body.String())
		}
		var env ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error.Code == nil || *env.Error.Code != tc.code || env.Error.Message == "" {
			t.Fatalf("%s: want an OpenAI error with code %s, got %s", name, tc.code, rec.Body.String())
		}
		if fwd.got.Provider != nil {
			t.Fatalf("%s: nothing may be forwarded", name)
		}
	}
}

// buildEditForm is OpenAI's /images/edits request: a multipart form with the
// image file(s), the prompt and the model.
func buildEditForm(t *testing.T, model string, n string) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("image[]", "lighthouse.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("\x89PNG\r\n\x1a\n--x--\r\nnot a boundary\x00binary"))
	_ = w.WriteField("prompt", "replace the sky with the Milky Way")
	_ = w.WriteField("model", model)
	if n != "" {
		_ = w.WriteField("n", n)
	}
	_ = w.WriteField("quality", "high")
	_ = w.Close()
	return w.FormDataContentType(), buf.Bytes()
}

func TestEdit_ForwardsTheMultipartFormWithOnlyTheModelRewritten(t *testing.T) {
	gin.SetMode(gin.TestMode)
	contentType, raw := buildEditForm(t, "openai/gpt-image-2", "2")
	fwd := &recordingForwarder{answer: `{"created":1,"data":[{"b64_json":"QUJD"},{"b64_json":"REVG"}]}`}
	var adm passthrough.Admission
	h := &ImageHandler{forwarder: fwd, resolver: &catalogResolver{}, imagesCap: 10, forward: capturing(&adm)}
	c, rec := newCtx(http.MethodPost, "/v1/images/edits", contentType, raw)
	h.Edit(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if fwd.got.Path != "/images/edits" || fwd.got.Header.Get("Content-Type") != contentType {
		t.Fatalf("path %s, content type %q", fwd.got.Path, fwd.got.Header.Get("Content-Type"))
	}
	want := bytes.Replace(raw, []byte("\r\n\r\nopenai/gpt-image-2\r\n"), []byte("\r\n\r\ngpt-image-2\r\n"), 1)
	if !bytes.Equal(fwd.got.Body, want) {
		t.Fatalf("only the model field's value may change:\n got %q\nwant %q", fwd.got.Body, want)
	}
	if adm.Images != 2 || adm.RewriteBody == nil || adm.Classification == nil || adm.Classification.Producer != billingroute.ProducerImageEdit {
		t.Fatalf("admission: images=%d rewrite=%v producer=%v", adm.Images, adm.RewriteBody != nil, adm.Classification)
	}
	// The image bytes are not a prompt: the input estimate covers the text fields only.
	if adm.EstimatedInputTokens <= 0 || adm.EstimatedInputTokens > 64 {
		t.Fatalf("input estimate should cover the short text fields, got %d", adm.EstimatedInputTokens)
	}
	if !strings.Contains(string(fwd.got.Body), "not a boundary\x00binary") {
		t.Fatal("the image bytes must reach the provider untouched")
	}
}

func TestEdit_TwoModelPartsAre400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("model", "openai/gpt-image-2")
	_ = w.WriteField("prompt", "p")
	_ = w.WriteField("model", "ghost")
	_ = w.Close()
	fwd := &recordingForwarder{}
	h := &ImageHandler{forwarder: fwd, resolver: &catalogResolver{}}
	c, rec := newCtx(http.MethodPost, "/v1/images/edits", w.FormDataContentType(), buf.Bytes())
	h.Edit(c)
	if rec.Code != http.StatusBadRequest || fwd.got.Provider != nil {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestEstimateTextTokensMatchesTheSharedEstimator(t *testing.T) {
	for _, n := range []int64{0, 1, 3, 4, 5, 4097, 32 << 20} {
		want := usagelimits.EstimateTextTokens(strings.Repeat("x", int(n)))
		if got := estimateTextTokens(n); got != want {
			t.Fatalf("%d bytes: got %d want %d", n, got, want)
		}
	}
}

func TestEdit_UnknownModelInTheFormIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	contentType, raw := buildEditForm(t, "ghost", "")
	fwd := &recordingForwarder{}
	h := &ImageHandler{forwarder: fwd, resolver: &catalogResolver{}}
	c, rec := newCtx(http.MethodPost, "/v1/images/edits", contentType, raw)
	h.Edit(c)
	if rec.Code != http.StatusNotFound || fwd.got.Provider != nil {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// The admission an image forward makes prices images, not output tokens, and
// a count over the cap is unboundable rather than clamped (the bytes are the
// customer's). Pinned here against the real passthrough translation so the
// handler's Admission and the gate request cannot drift apart.
func TestImagesAdmissionPricesTheDeclaredCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, n := range []int64{1, 10, 11} {
		var adm passthrough.Admission
		h := &ImageHandler{forwarder: &recordingForwarder{answer: `{"data":[]}`}, resolver: &catalogResolver{}, imagesCap: 10, forward: capturing(&adm)}
		c, _ := newCtx(http.MethodPost, "/v1/images/generations", "application/json", []byte(`{"model":"openai/gpt-image-2","prompt":"x","n":`+strconv.FormatInt(n, 10)+`}`))
		h.Generate(c)
		req := passthrough.GateRequest(adm, nil)
		if req.Dialect != billingceiling.DialectImages || req.Units.Images != n || req.Units.Choices != 0 || req.RefuseChoicesAboveCap {
			t.Fatalf("n=%d: gate request %+v", n, req)
		}
		if over := n > 10; (req.UnboundableReason != "") != over {
			t.Fatalf("n=%d: unboundable=%q", n, req.UnboundableReason)
		}
	}
}
