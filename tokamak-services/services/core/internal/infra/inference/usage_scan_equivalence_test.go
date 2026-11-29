package inference

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// The chunk-wise usage scanner must agree with the byte-at-a-time original
// (usage_scan_oracle_test.go) on every input and every chunk split: same
// usage figures, presence flags, model, ids, finish reason and error class.

// splitPlan returns chunk lengths covering n bytes, derived from seed. Seed 0
// is "one write"; small seeds pin fixed sizes; the rest are random cuts.
func splitPlan(n int, seed int64) []int {
	fixed := map[int64]int{1: 1, 2: 2, 3: 3, 4: 7, 5: 137, 6: 4096, 7: 4099, 8: 32 << 10}
	var plan []int
	if seed == 0 {
		return []int{n}
	}
	if size, ok := fixed[seed]; ok {
		for rem := n; rem > 0; rem -= min(size, rem) {
			plan = append(plan, min(size, rem))
		}
		return plan
	}
	rng := rand.New(rand.NewSource(seed))
	for rem := n; rem > 0; {
		var size int
		switch rng.Intn(4) {
		case 0:
			size = 1 + rng.Intn(4)
		case 1:
			size = 1 + rng.Intn(64)
		case 2:
			size = 1 + rng.Intn(1024)
		default:
			size = 1 + rng.Intn(16<<10)
		}
		size = min(size, rem)
		plan = append(plan, size)
		rem -= size
	}
	return plan
}

func feedPlan(w interface{ Write([]byte) (int, error) }, body []byte, plan []int) {
	for _, n := range plan {
		// A fresh copy per write so neither implementation can lean on
		// retaining (or mutating) the caller's buffer.
		chunk := append([]byte(nil), body[:n]...)
		_, _ = w.Write(chunk)
		body = body[n:]
	}
}

// checkScannerEquivalence feeds body to both implementations with the same
// chunk boundaries and reports any difference in what they extract.
func checkScannerEquivalence(t testing.TB, contentType string, body []byte, seed int64) {
	t.Helper()
	plan := splitPlan(len(body), seed)
	got := newUsageScanner(contentType)
	want := newLegacyUsageScanner(contentType)
	feedPlan(got, body, plan)
	feedPlan(want, body, plan)
	if !got.sse {
		// The JSON path's projection is compared structurally as well.
		if !bytes.Equal(got.projection.out.Bytes(), want.projection.out.Bytes()) ||
			got.projection.invalid != want.projection.invalid ||
			got.projection.inString != want.projection.inString ||
			got.projection.images != want.projection.images ||
			len(got.projection.stack) != len(want.projection.stack) {
			t.Fatalf("projection diverged (contentType=%q seed=%d len=%d):\n got out=%q invalid=%v inString=%v images=%d depth=%d\nwant out=%q invalid=%v inString=%v images=%d depth=%d",
				contentType, seed, len(body),
				got.projection.out.Bytes(), got.projection.invalid, got.projection.inString, got.projection.images, len(got.projection.stack),
				want.projection.out.Bytes(), want.projection.invalid, want.projection.inString, want.projection.images, len(want.projection.stack))
		}
	}
	gu, wu := got.Usage(), want.Usage()
	if !reflect.DeepEqual(gu, wu) {
		t.Fatalf("usage diverged (contentType=%q seed=%d len=%d body=%.300q):\n got %+v\nwant %+v", contentType, seed, len(body), body, *gu, *wu)
	}
}

// edgeCases are hand-written inputs aimed at each state the scanner tracks.
func edgeCases() []usageFixture {
	sse := "text/event-stream"
	js := "application/json"
	huge := strings.Repeat(`"input_tokens":1,`, 5000)
	return []usageFixture{
		{"done_only", sse, "data: [DONE]\n\n"},
		{"explicit_zero_chat", sse, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n"},
		{"explicit_zero_messages", sse, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n"},
		{"missing_usage", sse, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"stop"}]}` + "\n\n"},
		{"empty_usage_object", sse, `data: {"type":"message_delta","usage":{}}` + "\n\n"},
		{"null_usage", sse, `data: {"type":"message_delta","usage":null}` + "\n\n"},
		{"crlf", sse, "event: message_delta\r\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\r\n\r\n"},
		{"cr_only_lines", sse, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\r\rdata: {\"usage\":{\"input_tokens\":3}}\r\n"},
		{"no_space_after_colon", sse, `data:{"type":"message_delta","usage":{"output_tokens":9}}` + "\n"},
		{"no_trailing_newline", sse, `data: {"type":"message_delta","usage":{"output_tokens":11}}`},
		{"short_lines", sse, "d\nda\ndat\ndata\ndata:\n:\n\n: ping\n\nevent: x\n"},
		{"five_space_prefix", sse, "data: {\"usage\":{\"input_tokens\":4,\n     \n\"output_tokens\":5}}\n\n"},
		{"multiline_data", sse, "data: {\"type\":\"message_delta\",\ndata: \"usage\":{\"output_tokens\":12}}\n\n"},
		{"multiline_split_string", sse, "data: {\"type\":\"mess\ndata: age_delta\",\"usage\":{\"output_tokens\":12}}\n\n"},
		{"multiline_then_blank", sse, "data: {\"usage\":{\"output_tokens\":12}\n\ndata: {\"usage\":{\"output_tokens\":3}}\n\n"},
		{"invalid_then_valid", sse, "data: {\"usage\":{\"output_tokens\":12}}}\ndata: {\"usage\":{\"input_tokens\":2}}\n\n"},
		{"error_event", sse, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"x\"}}\n\n"},
		{"response_failed", sse, "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"r\",\"status\":\"failed\"}}\n\n"},
		{"invalid_utf8_content", sse, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"\xff\xfe\xc3\"}}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1}}\n\n"},
		{"invalid_utf8_key", sse, "data: {\"us\xffage\":{\"input_tokens\":3},\"model\xc3\":\"m\",\"usage\":{\"output_tokens\":1}}\n\n"},
		{"invalid_utf8_value", sse, "data: {\"model\":\"m\xff\xc3\",\"id\":\"\xe2\x82\",\"usage\":{\"output_tokens\":1}}\n\n"},
		{"multibyte_values", sse, "data: {\"model\":\"模型-🚀\",\"id\":\"ид\",\"usage\":{\"output_tokens\":1}}\n\n"},
		{"escaped_keys", sse, `data: {"us\u0061ge":{"input_tokens":3},"\u006dodel":"m","type":"x"}` + "\n\n"},
		{"escaped_key_bad_escape", sse, `data: {"us\xage":{"input_tokens":3},"usage":{"input_tokens":5}}` + "\n\n"},
		{"escaped_key_surrogate", sse, `data: {"\ud83d\ude80":1,"\ud800":2,"usage":{"input_tokens":5}}` + "\n\n"},
		{"escaped_values", sse, `data: {"model":"a\"b\\c\u00e9\n","type":"\u0065rror"}` + "\n\n"},
		{"case_variant_keys", sse, `data: {"usage":{"input_tokens":3},"Usage":null,"USAGE":{"input_tokens":9},"Model":"x"}` + "\n\n"},
		{"duplicate_keys", sse, `data: {"usage":{"input_tokens":3},"usage":{"output_tokens":4}}` + "\n\n"},
		{"numbers", sse, `data: {"usage":{"input_tokens":1e3,"output_tokens":-1,"cache_read_input_tokens":1.5}}` + "\ndata: {\"usage\":{\"input_tokens\":99999999999999999999}}\n\ndata: {\"usage\":{\"input_tokens\":12abc}}\n\n"},
		{"bare_scalars", sse, "data: 123\n\ndata: true\n\ndata: \"str\"\n\ndata: null\n\n"},
		{"control_char_in_string", sse, "data: {\"model\":\"a\x01b\",\"usage\":{\"input_tokens\":1}}\n\n"},
		{"tab_in_string", sse, "data: {\"model\":\"a\tb\",\"usage\":{\"input_tokens\":1}}\n\n"},
		{"long_kept_string", sse, `data: {"model":"` + strings.Repeat("m", 600) + `","usage":{"input_tokens":1}}` + "\n\n"},
		{"long_key", sse, `data: {"` + strings.Repeat("k", 600) + `":1,"usage":{"input_tokens":1}}` + "\n\n"},
		{"long_scalar", sse, `data: {"usage":{"input_tokens":` + strings.Repeat("1", 70) + `}}` + "\n\n"},
		{"long_inactive_string", sse, `data: {"choices":[{"delta":{"content":"` + strings.Repeat("x\\\"y", 30000) + `"}}],"usage":{"input_tokens":1}}` + "\n\n"},
		{"projection_overflow", sse, `data: {"usage":{` + huge + `"output_tokens":1}}` + "\n\n"},
		{"deep_nesting", sse, "data: " + strings.Repeat("[", 130) + strings.Repeat("]", 130) + "\n\n"},
		{"nested_usage_impersonation", sse, `data: {"output":[{"usage":{"input_tokens":999}}],"usage":{"output_tokens":1}}` + "\n\n"},
		{"unicode_whitespace_line", sse, "data: {\"usage\":{\"input_tokens\":4,\n\u0085\ndata: \"output_tokens\":5}}\n\n"},
		{"estimated_frames", sse, "data: {\"id\":\"a\",\"object\":\"chat.completion.chunk\",\"usage\":{\"prompt_tokens\":2045,\"completion_tokens\":1,\"estimated\":true}}\n\ndata: {\"id\":\"a\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":3}}\n\n"},
		{"responses_delta_string", sse, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\",\"model\":\"m\",\"usage\":{\"input_tokens\":5}}\n\n"},
		{"delta_string_in_message", sse, `data: {"type":"message_start","message":{"delta":"x","model":"m","usage":{"input_tokens":5}}}` + "\n\n"},
		{"delta_string_in_response", sse, `data: {"type":"response.completed","response":{"delta":"x","id":"r","usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n"},
		{"delta_number", sse, `data: {"delta":5,"usage":{"input_tokens":5}}` + "\n\ndata: {\"delta\":null,\"usage\":{\"output_tokens\":5}}\n\n"},
		{"delta_escaped_key", sse, `data: {"d\u0065lta":"x","usage":{"input_tokens":5}}` + "\n\ndata: {\"Delta\":\"x\",\"usage\":{\"output_tokens\":5}}\n\n"},
		{"delta_after_close", sse, `data: {"usage":{"input_tokens":5}}{"delta":"x"}` + "\n\n"},
		{"delta_array_top", sse, `data: ["delta","x"]` + "\n\n"},
		{"delta_multiline", sse, "data: {\"delta\":\n\ndata: {\"usage\":{\"output_tokens\":5}}\n\ndata: {\"usage\":\ndata: {\"input_tokens\":2}}\n\n"},
		{"repeated_identical_frames", sse, strings.Repeat(`data: {"id":"a","object":"chat.completion.chunk","usage":{"prompt_tokens":3,"completion_tokens":1}}`+"\n\n", 5) + strings.Repeat(`data: {"type":"message_delta","usage":{"output_tokens":4}}`+"\n\n", 3)},
		{"same_length_different_frames", sse, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\ndata: {\"id\":\"a\",\"object\":\"chat.completion.chunk\",\"usage\":{\"prompt_tokens\":1}}\n\ndata: {\"id\":\"b\",\"object\":\"chat.completion.chunk\",\"usage\":{\"prompt_tokens\":1}}\n\n"},
		{"json_delta_string", js, `{"delta":"x","model":"m","usage":{"prompt_tokens":1}}`},
		{"json_body", js, `{"object":"chat.completion","model":"m","usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}}`},
		{"json_images", js, `{"created":1,"data":[{"b64_json":"QUJD"},{"url":"u"},[1],"s",2],"usage":{"input_tokens":31,"output_tokens":4}}`},
		{"json_invalid_utf8", js, "{\"model\":\"\xff\",\"choices\":[{\"message\":{\"content\":\"\xc3\x28\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1}}"},
		{"json_trailing_garbage", js, `{"usage":{"prompt_tokens":1}} x`},
		{"json_truncated", js, `{"usage":{"prompt_tokens":1`},
		{"json_sse_looking", js, "data: {\"usage\":{\"prompt_tokens\":1}}\n\n"},
	}
}

func TestUsageScannerMatchesOracle(t *testing.T) {
	cases := append(equivalenceFixtures(), edgeCases()...)
	for _, size := range benchSizes {
		cases = append(cases, benchFixtures(size)...)
	}
	runs := 0
	for _, tc := range cases {
		body := []byte(tc.body)
		for seed := int64(0); seed < 24; seed++ {
			// Byte-at-a-time feeds of the large fixtures add time, not
			// coverage: the every-cut test already splits at each offset.
			if len(body) > 16<<10 && seed >= 1 && seed <= 4 {
				continue
			}
			checkScannerEquivalence(t, tc.contentType, body, seed)
			runs++
		}
		// Every SSE case is also replayed as JSON and vice versa: the
		// projection must agree on bytes it was not designed for.
		other := "application/json"
		if !strings.Contains(tc.contentType, "event-stream") {
			other = "text/event-stream"
		}
		checkScannerEquivalence(t, other, body, 9)
		runs++
	}
	t.Logf("%d cases, %d scanner comparisons", len(cases), runs)
}

// Every single-byte split point of a small mixed stream, so a UTF-8 sequence,
// an escape, a key, "data:" and "\r\n" are each cut at every offset.
func TestUsageScannerMatchesOracleAtEveryCut(t *testing.T) {
	body := []byte(chatSSE(700, fixtureOptions{usage: "full", crlf: true, done: true}) +
		messagesSSE(400, fixtureOptions{usage: "zero"}) +
		"data: {\"model\":\"模型\xff\",\"us\\u0061ge\":{\"input_tokens\":3}}\n\n")
	for cut := 0; cut <= len(body); cut++ {
		for _, ct := range []string{"text/event-stream", "application/json"} {
			got := newUsageScanner(ct)
			want := newLegacyUsageScanner(ct)
			for _, w := range []interface{ Write([]byte) (int, error) }{got, want} {
				_, _ = w.Write(append([]byte(nil), body[:cut]...))
				_, _ = w.Write(append([]byte(nil), body[cut:]...))
			}
			if gu, wu := got.Usage(), want.Usage(); !reflect.DeepEqual(gu, wu) {
				t.Fatalf("cut %d (%s): got %+v want %+v", cut, ct, *gu, *wu)
			}
		}
	}
}

func FuzzUsageScannerMatchesOracle(f *testing.F) {
	for _, tc := range edgeCases() {
		f.Add([]byte(tc.body), strings.Contains(tc.contentType, "event-stream"), int64(11))
	}
	for _, tc := range equivalenceFixtures() {
		if len(tc.body) <= 8<<10 {
			f.Add([]byte(tc.body), strings.Contains(tc.contentType, "event-stream"), int64(len(tc.body)))
		}
	}
	f.Fuzz(func(t *testing.T, body []byte, sse bool, seed int64) {
		ct := "application/json"
		if sse {
			ct = "text/event-stream"
		}
		if seed < 0 {
			seed = -seed
		}
		checkScannerEquivalence(t, ct, body, seed)
		checkProjectionKey(t, append(append([]byte{'"'}, body...), '"'))
	})
}

// checkProjectionKey pins decodeProjectionKey to json.Unmarshal exactly: the
// same string (U+FFFD replacement included) and the same failures.
func checkProjectionKey(t testing.TB, token []byte) {
	t.Helper()
	var want string
	wantErr := json.Unmarshal(token, &want) != nil
	got, ok := decodeProjectionKey(token)
	if ok == wantErr || (ok && got != want) {
		t.Fatalf("decodeProjectionKey(%q) = %q, %v; json.Unmarshal = %q, err=%v", token, got, ok, want, wantErr)
	}
}

func TestDecodeProjectionKeyMatchesUnmarshal(t *testing.T) {
	inner := []string{"", "usage", "Usage", "model", "created", "unknown_key", "us\\u0061ge", "\\ud800", "\\ud83d\\ude80",
		"\\x", "\\", "a\"b", "\xff", "us\xffage", "\xc3\x28", "\xef\xbf\xbd", "模型", "\x01", "\t", "\u2028"}
	for _, s := range inner {
		checkProjectionKey(t, []byte(`"`+s+`"`))
	}
	for b := 0; b < 256; b++ {
		checkProjectionKey(t, []byte{'"', byte(b), '"'})
		checkProjectionKey(t, []byte{'"', 'k', byte(b), 'k', '"'})
	}
}

// TestUsageScannerOracleIsTheOriginal guards the oracle itself: on the
// existing behavioural fixtures it produces the figures those tests pin.
func TestUsageScannerOracleIsTheOriginal(t *testing.T) {
	s := newLegacyUsageScanner("text/event-stream")
	body := []byte(messagesSSE(4<<10, fixtureOptions{usage: "full"}))
	feedPlan(s, body, splitPlan(len(body), 5))
	u := s.Usage()
	want := fmt.Sprintf("%d/%d/%d/%d/%d", 1234, 567, 89, 44, 22)
	if got := fmt.Sprintf("%d/%d/%d/%d/%d", u.PromptTokens, u.CompletionTokens, u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens); got != want || !u.Found {
		t.Fatalf("oracle extracted %s found=%v, want %s", got, u.Found, want)
	}
}
