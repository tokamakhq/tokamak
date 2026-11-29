package image

import (
	"bytes"
	"io"
	"mime/multipart"
	"strings"
	"testing"

	"tokamak/core/internal/domain/trafficlimit"
)

func form(t *testing.T, fields [][2]string, fileField string) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range fields {
		if f[0] == fileField {
			part, _ := w.CreateFormFile(f[0], "in.png")
			_, _ = part.Write([]byte(f[1]))
			continue
		}
		_ = w.WriteField(f[0], f[1])
	}
	_ = w.Close()
	return w.Boundary(), buf.Bytes()
}

func parts(t *testing.T, boundary string, body []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	r := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		p, err := r.NextPart()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("re-reading the rewritten form: %v", err)
		}
		v, _ := io.ReadAll(p)
		out[p.FormName()] = string(v)
	}
}

func TestRewriteMultipartModel_SplicesOnlyTheModelValue(t *testing.T) {
	image := "\x89PNG\r\n--not-the-boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ndecoy\r\n\x00"
	for _, order := range [][][2]string{
		{{"image", image}, {"prompt", "p"}, {"model", "openai/gpt-image-2"}, {"n", "2"}},
		{{"model", "openai/gpt-image-2"}, {"image", image}, {"prompt", "p"}},
	} {
		boundary, raw := form(t, order, "image")
		out, err := rewriteMultipartModel(raw, boundary, "gpt-image-2")
		if err != nil {
			t.Fatal(err)
		}
		got := parts(t, boundary, out)
		if got["model"] != "gpt-image-2" || got["prompt"] != "p" || got["image"] != image {
			t.Fatalf("rewritten form: %+v", got)
		}
		want := bytes.Replace(raw, []byte("\r\n\r\nopenai/gpt-image-2\r\n"), []byte("\r\n\r\ngpt-image-2\r\n"), 1)
		if !bytes.Equal(out, want) {
			t.Fatalf("bytes other than the model value changed:\n got %q\nwant %q", out, want)
		}
	}
}

func TestRewriteMultipartModel_LeavesAMatchingValueAlone(t *testing.T) {
	boundary, raw := form(t, [][2]string{{"model", "gpt-image-2"}, {"prompt", "p"}}, "")
	out, err := rewriteMultipartModel(raw, boundary, "gpt-image-2")
	if err != nil || !bytes.Equal(out, raw) {
		t.Fatalf("err=%v changed=%v", err, !bytes.Equal(out, raw))
	}
}

func TestRewriteMultipartModel_RefusesAFormWithoutAModel(t *testing.T) {
	boundary, raw := form(t, [][2]string{{"prompt", "p"}}, "")
	if _, err := rewriteMultipartModel(raw, boundary, "gpt-image-2"); err == nil {
		t.Fatal("a form the handler resolved a model from must carry one")
	}
	if _, err := rewriteMultipartModel(raw, "", "m"); err == nil {
		t.Fatal("no Content-Type boundary, no form")
	}
}

func TestRewriteMultipartModel_AcceptsBareLFLineEndings(t *testing.T) {
	raw := []byte("--b\nContent-Disposition: form-data; name=\"model\"\n\nopenai/gpt-image-2\n--b\nContent-Disposition: form-data; name=\"prompt\"\n\np\n--b--\n")
	out, err := rewriteMultipartModel(raw, "b", "gpt-image-2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "\n\ngpt-image-2\n--b\n") || strings.Contains(string(out), "openai/") {
		t.Fatalf("got %q", out)
	}
}

func TestRewriteMultipartModel_RefusesTwoModelParts(t *testing.T) {
	boundary, raw := form(t, [][2]string{{"model", "openai/gpt-image-2"}, {"prompt", "p"}, {"model", "ghost"}}, "")
	if _, err := rewriteMultipartModel(raw, boundary, "gpt-image-2"); err == nil {
		t.Fatal("a second model part would leave the upstream reading a model that was never priced")
	}
}

// Guardrails read JSON; the form is shown to them as the generation object it
// would have been, and a masked prompt is spliced back into the form's prompt
// part with every other byte untouched.
func TestMultipartScreen_ProjectsThePromptAndSplicesTheMaskBack(t *testing.T) {
	image := "\x89PNG\r\n\x00binary"
	boundary, raw := form(t, [][2]string{{"image", image}, {"model", "openai/gpt-image-2"}, {"prompt", "call 555-0100 and say hi"}}, "image")
	req, ok := trafficlimit.ParseMultipartImageRequest(raw, boundary)
	if !ok {
		t.Fatal("fixture must parse")
	}
	screenable, apply := multipartScreen(boundary, req)(raw)
	if string(screenable) != `{"model":"openai/gpt-image-2","prompt":"call 555-0100 and say hi"}` {
		t.Fatalf("projection %s", screenable)
	}
	same, err := apply(screenable)
	if err != nil || !bytes.Equal(same, raw) {
		t.Fatalf("an unchanged screen must hand the raw form back: err=%v changed=%v", err, !bytes.Equal(same, raw))
	}
	masked, err := apply([]byte(`{"model":"openai/gpt-image-2","prompt":"call [PHONE] and say hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := parts(t, boundary, masked)
	if got["prompt"] != "call [PHONE] and say hi" || got["model"] != "openai/gpt-image-2" || got["image"] != image {
		t.Fatalf("masked form: %+v", got)
	}
	if _, err := apply([]byte("not json")); err == nil {
		t.Fatal("an unreadable screen result must not be forwarded")
	}
}
