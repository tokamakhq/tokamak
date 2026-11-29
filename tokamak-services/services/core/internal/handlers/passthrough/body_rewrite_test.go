package passthrough

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRewriteBody_SubstitutesModelAndNothingElse(t *testing.T) {
	raw := []byte("{\n  \"model\": \"public/gpt\",\n  \"messages\": [ {\"role\":\"user\",\"content\":\"hi\"} ],\n  \"temperature\": 0.50,\n  \"unknown_field\": {\"kept\": [1,2,3]}\n}\n")
	out, err := RewriteBody(raw, "gpt-4o-2024-08-06", false)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"model\": \"gpt-4o-2024-08-06\",\n  \"messages\": [ {\"role\":\"user\",\"content\":\"hi\"} ],\n  \"temperature\": 0.50,\n  \"unknown_field\": {\"kept\": [1,2,3]}\n}\n"
	if string(out) != want {
		t.Fatalf("body was rewritten beyond the model value:\n got: %s\nwant: %s", out, want)
	}
}

func TestRewriteBody_LeavesAMatchingModelUntouched(t *testing.T) {
	raw := []byte(`{"model":"same","n":1}`)
	out, err := RewriteBody(raw, "same", false)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(raw) {
		t.Fatalf("a body already carrying the provider id must go out byte-identical, got %s", out)
	}
}

func TestRewriteBody_RewritesEveryTopLevelModelKey(t *testing.T) {
	raw := []byte(`{"model":"a","x":{"model":"nested-stays"},"MODEL":"b"}`)
	out, err := RewriteBody(raw, "z", false)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"model":"z","x":{"model":"nested-stays"},"MODEL":"z"}` {
		t.Fatalf("duplicate/case-folded top-level keys must all be rewritten, nested ones never: %s", out)
	}
}

func TestRewriteBody_StreamUsageInsertedWhenStreaming(t *testing.T) {
	raw := []byte(`{"model":"m","stream":true}`)
	out, err := RewriteBody(raw, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"model":"m","stream":true,"stream_options":{"include_usage":true}}` {
		t.Fatalf("got %s", out)
	}
	var check map[string]any
	if err := json.Unmarshal(out, &check); err != nil {
		t.Fatalf("rewritten body is not valid JSON: %v", err)
	}
}

func TestRewriteBody_StreamUsageMergedIntoExistingOptions(t *testing.T) {
	raw := []byte(`{"stream":true,"stream_options":{"include_usage":false,"other":1},"model":"m"}`)
	out, err := RewriteBody(raw, "p", true)
	if err != nil {
		t.Fatal(err)
	}
	var check struct {
		Model         string                     `json:"model"`
		StreamOptions map[string]json.RawMessage `json:"stream_options"`
	}
	if err := json.Unmarshal(out, &check); err != nil {
		t.Fatal(err)
	}
	if check.Model != "p" {
		t.Fatalf("model not substituted: %s", out)
	}
	if string(check.StreamOptions["include_usage"]) != "true" || string(check.StreamOptions["other"]) != "1" {
		t.Fatalf("stream_options must gain include_usage and keep its other members: %s", out)
	}
}

func TestRewriteBody_NotStreamingLeavesOptionsAlone(t *testing.T) {
	for _, raw := range []string{`{"model":"m"}`, `{"model":"m","stream":false}`, `{"model":"m","stream":"true"}`} {
		out, err := RewriteBody([]byte(raw), "", true)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != raw {
			t.Fatalf("%s: a non-streaming body must not gain stream_options, got %s", raw, out)
		}
	}
}

func TestRewriteBody_AlreadyIncludingUsageIsUntouched(t *testing.T) {
	raw := `{"stream":true,"stream_options":{"include_usage":true}}`
	out, err := RewriteBody([]byte(raw), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != raw {
		t.Fatalf("got %s", out)
	}
}

func TestRewriteBody_NothingToDoReturnsInput(t *testing.T) {
	raw := []byte(`not even json`)
	out, err := RewriteBody(raw, "", false)
	if err != nil || string(out) != string(raw) {
		t.Fatalf("with no edits requested the body must pass through untouched, got %s / %v", out, err)
	}
}

func TestRewriteBody_RejectsNonObjects(t *testing.T) {
	for _, raw := range []string{`[1,2]`, `"str"`, `{"model":"m"} trailing`, `{"model":`, ``} {
		if _, err := RewriteBody([]byte(raw), "p", false); err == nil {
			t.Errorf("%q: a body that is not one JSON object cannot have its model substituted", raw)
		}
	}
}

func TestRewriteBody_EmptyObjectGainsStreamOptionsWithoutLeadingComma(t *testing.T) {
	// Degenerate but must stay valid JSON: no keys means no comma.
	out, err := RewriteBody([]byte(`{}`), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{}` {
		t.Fatalf("an object with no stream key is not streaming; got %s", out)
	}
}

func TestParseBodyShape_ReadsModelAndStream(t *testing.T) {
	shape := parseBodyShape([]byte(`{"MODEL":"pub/id","stream":true,"n":2}`))
	if shape.Model != "pub/id" || !shape.Stream || shape.Choices != 2 {
		t.Fatalf("got %+v", shape)
	}
	if ModelOf([]byte(`{"model": 12}`)) != "" {
		t.Fatal("a non-string model must read as absent")
	}
}

// TestRewriteBody_FoldedIncludeUsageCannotShadowTheInjectedOne: a Go-style
// decoder folds keys case-insensitively (including Unicode look-alikes such as
// the long s), so any member that folds to include_usage is removed rather than
// left to be read after the injected one.
func TestRewriteBody_FoldedIncludeUsageCannotShadowTheInjectedOne(t *testing.T) {
	for _, raw := range []string{
		`{"stream":true,"stream_options":{"Include_Usage":false}}`,
		`{"stream":true,"stream_options":{"include_uſage":false,"x":1}}`,
		`{"stream":true,"stream_options":{"include_usage":true,"include_usage":false}}`,
	} {
		out, err := RewriteBody([]byte(raw), "", true)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		var check struct {
			StreamOptions map[string]json.RawMessage `json:"stream_options"`
		}
		if err := json.Unmarshal(out, &check); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		if string(check.StreamOptions["include_usage"]) != "true" || strings.Count(string(out), "sage") != 1 {
			t.Fatalf("%s: exactly one include_usage, and it must be true: %s", raw, out)
		}
	}
}

// TestRewriteBody_StreamOptionsMembersKeepTheirBytesAndOrder: the merge splices
// the original member bytes back in order instead of round-tripping a map.
func TestRewriteBody_StreamOptionsMembersKeepTheirBytesAndOrder(t *testing.T) {
	raw := []byte(`{"stream":true,"stream_options":{"z":1.50,"a":"A","z":2,"n":null},"model":"m"}`)
	out, err := RewriteBody(raw, "m", true)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"stream":true,"stream_options":{"include_usage":true,"z":1.50,"a":"A","z":2,"n":null},"model":"m"}`
	if string(out) != want {
		t.Fatalf("\n got %s\nwant %s", out, want)
	}
	if out, err := RewriteBody([]byte(`{"stream":true,"stream_options":null}`), "", true); err != nil || string(out) != `{"stream":true,"stream_options":{"include_usage":true}}` {
		t.Fatalf("null stream_options must become the object: %s %v", out, err)
	}
	if _, err := RewriteBody([]byte(`{"stream":true,"stream_options":"yes"}`), "", true); err == nil {
		t.Fatal("a non-object stream_options must be refused, not repaired")
	}
}

// TestRewriteBody_NonStringModelIsRefused: a malformed model is the caller's
// request; substituting a valid string would forward something they never sent.
func TestRewriteBody_NonStringModelIsRefused(t *testing.T) {
	for _, raw := range []string{`{"model":null}`, `{"model":7}`, `{"model":{"id":"x"}}`} {
		if _, err := RewriteBody([]byte(raw), "m", false); err == nil {
			t.Fatalf("%s: expected an error", raw)
		}
	}
}

// TestRewriteBody_ForcesEveryTopLevelStreamOptions: duplicate top-level keys are
// valid JSON and a provider may keep the first or the last, so every
// stream_options occurrence is forced — the same defence `model` gets.
func TestRewriteBody_ForcesEveryTopLevelStreamOptions(t *testing.T) {
	raw := `{"model":"m","stream":true,"stream_options":{"include_usage":false},"messages":[],"stream_options":{"foo":"bar"}}`
	out, err := RewriteBody([]byte(raw), "", true)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[],"stream_options":{"include_usage":true,"foo":"bar"}}`
	if string(out) != want {
		t.Fatalf("\n got %s\nwant %s", out, want)
	}
	// Duplicate `stream` keys: any true means the body may stream, so it is
	// metered even when the last occurrence says false.
	out, err = RewriteBody([]byte(`{"stream":true,"stream":false}`), "", true)
	if err != nil || !strings.Contains(string(out), `"include_usage":true`) {
		t.Fatalf("got %s %v", out, err)
	}
}

// TestRewriteBody_InterleavedModelAndStreamOptionsEditsStayOrdered: edits are
// collected in two passes (model edits as seen, stream_options edits deferred
// until `stream` is known) and must still be applied strictly from the end of
// the body, whatever order they were collected in.
func TestRewriteBody_InterleavedModelAndStreamOptionsEditsStayOrdered(t *testing.T) {
	raw := `{"stream_options":{"a":1},"model":"public/x","stream":true,"stream_options":{"b":2},"model":"public/y","tail":true}`
	out, err := RewriteBody([]byte(raw), "upstream-model", true)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"stream_options":{"include_usage":true,"a":1},"model":"upstream-model","stream":true,"stream_options":{"include_usage":true,"b":2},"model":"upstream-model","tail":true}`
	if string(out) != want {
		t.Fatalf("\n got %s\nwant %s", out, want)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}
