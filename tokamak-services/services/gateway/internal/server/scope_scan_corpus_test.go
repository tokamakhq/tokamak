package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"tokamak/contract"
)

// The adversarial scope corpus .
//
// scopeFromBody used to decode the whole body into map[string]any to read up
// to eight top-level keys. It now scans the top-level keys in one pass. The
// scope keys decide the scope claims the gateway authorizes against, so the
// scan must keep every behaviour of the decode, including the odd ones:
// invalid JSON anywhere (and any number too large for a float64, anywhere)
// yields no scope; the last duplicate wins; a zero value falls through to the
// next spelling; a fractional number does not count but 1e3 and 1.0 do; a
// negative number passes while a negative string becomes 0; an overflowing
// digit string saturates. A port that "fixed" any of these would change who
// is authorized for what.
//
// legacyScopeFromBody below is the pre-change implementation, copied
// verbatim (identifiers renamed only), and every case is run through both.
// Captured client bodies can be added from outside the repo (they carry
// client identifiers and are never committed):
//
//	TOKAMAK_SCOPE_CORPUS_DIR=/path/to/bodies go test -run TestScopeScanCorpus ./internal/server/

// ── the pre-change implementation, verbatim ────────────────────────────────

func legacyScopeFromBody(r *http.Request) (requestScope, bool) {
	if r.Body == nil || !bodyMayContainJSON(r) {
		return requestScope{}, false
	}
	limit := scopePeekLimit.Load()
	rest := r.Body
	peeked, err := io.ReadAll(io.LimitReader(rest, limit+1))
	if err != nil {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(peeked), rest), rest}
		return requestScope{}, false
	}
	if int64(len(peeked)) > limit {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(peeked), rest), rest}
		return requestScope{}, false
	}
	r.Body = io.NopCloser(bytes.NewReader(peeked))
	snapshot := append([]byte(nil), peeked...)
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(snapshot)), nil
	}
	r.ContentLength = int64(len(peeked))
	body := peeked
	if len(body) == 0 {
		return requestScope{}, false
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return requestScope{}, false
	}
	scope := requestScope{Kind: contract.ScopeNone}
	orgID := legacyFirstBodyInt64(payload, "organization_id", "organizationId", "org_id", "orgId")
	teamID := legacyFirstBodyInt64(payload, "team_id", "teamId")
	scope.OrganizationID = orgID
	scope.ParentTeamID = teamID
	switch {
	case teamID != 0:
		scope.Kind = contract.ScopeTeam
		scope.ID = teamID
	case orgID != 0:
		scope.Kind = contract.ScopeOrg
		scope.ID = orgID
	}
	return scope, scope.Kind != contract.ScopeNone || scope.OrganizationID != 0 || scope.ParentTeamID != 0
}

func legacyFirstBodyInt64(payload map[string]any, keys ...string) int64 {
	for _, key := range keys {
		if id := legacyAnyInt64(payload[key]); id != 0 {
			return id
		}
	}
	return 0
}

func legacyAnyInt64(value any) int64 {
	switch v := value.(type) {
	case float64:
		if v == float64(int64(v)) {
			return int64(v)
		}
	case string:
		return parseInt64(v)
	case json.Number:
		if id, err := v.Int64(); err == nil {
			return id
		}
	}
	return 0
}

// ── corpus ──────────────────────────────────────────────────────────────

type scopeCase struct {
	name        string
	contentType string
	body        []byte
	// failAfter, when >= 0, makes the body reader fail after that many bytes.
	failAfter int
	peekLimit int64
}

func jsonCase(name, body string) scopeCase {
	return scopeCase{name: name, contentType: "application/json", body: []byte(body), failAfter: -1}
}

func adversarialScopeCorpus() []scopeCase {
	big := strings.Repeat("x", 2<<20)
	cases := []scopeCase{
		jsonCase("plain org", `{"organization_id":7}`),
		jsonCase("every spelling", `{"organization_id":1,"organizationId":2,"org_id":3,"orgId":4,"team_id":5,"teamId":6,"project_id":7,"projectId":8}`),
		jsonCase("spelling order org", `{"orgId":4,"org_id":3}`),
		jsonCase("zero falls through", `{"organization_id":0,"organizationId":"0","org_id":null,"orgId":9}`),
		jsonCase("false falls through", `{"organization_id":false,"org_id":true,"orgId":"12"}`),
		jsonCase("object and array fall through", `{"organization_id":{"id":5},"organizationId":[5],"org_id":5}`),
		jsonCase("duplicate last wins", `{"organization_id":1,"organization_id":2}`),
		jsonCase("duplicate last wins zero", `{"organization_id":5,"organization_id":0,"org_id":8}`),
		jsonCase("duplicate type change", `{"team_id":"3","team_id":4.5,"teamId":6}`),
		jsonCase("nested decoy", `{"metadata":{"organization_id":99},"messages":[{"team_id":3}],"org_id":1}`),
		jsonCase("nested decoy only", `{"metadata":{"organization_id":99,"project_id":1}}`),
		jsonCase("decoy in string", `{"text":"\"organization_id\":5","x":1}`),
		jsonCase("escaped key", `{"organization_id":11}`),
		jsonCase("escaped key 2", `{"orgId":12}`),
		jsonCase("case differs", `{"Organization_Id":13,"ORG_ID":14}`),
		jsonCase("key with trailing space", `{"org_id ":15}`),
		jsonCase("huge integer", `{"organization_id":123456789012345678901234567890}`),
		jsonCase("2^53+1", `{"organization_id":9007199254740993}`),
		jsonCase("2^63", `{"organization_id":9223372036854775808}`),
		jsonCase("2^63-1", `{"organization_id":9223372036854775807}`),
		jsonCase("-2^63", `{"organization_id":-9223372036854775808}`),
		jsonCase("float overflow top", `{"organization_id":1e400}`),
		jsonCase("float overflow nested", `{"organization_id":7,"deep":[{"x":[1e999]}]}`),
		jsonCase("float overflow neg nested", `{"org_id":7,"n":-2e308}`),
		jsonCase("float underflow ok", `{"org_id":7,"n":1e-400}`),
		jsonCase("near max float", `{"org_id":7,"n":1.7976931348623157e308}`),
		jsonCase("long digits overflow", `{"org_id":7,"n":`+strings.Repeat("9", 400)+`}`),
		jsonCase("long digits fine", `{"org_id":7,"n":`+strings.Repeat("9", 300)+`}`),
		jsonCase("overflowing digit string", `{"organization_id":"99999999999999999999999"}`),
		jsonCase("negative overflowing digit string", `{"organization_id":"-99999999999999999999999","org_id":3}`),
		jsonCase("1e3", `{"organization_id":1e3}`),
		jsonCase("1E3", `{"team_id":1E+3}`),
		jsonCase("1.0", `{"organization_id":1.0}`),
		jsonCase("1.5 falls through", `{"organization_id":1.5,"org_id":2}`),
		jsonCase("-0", `{"organization_id":-0,"org_id":2}`),
		jsonCase("-0.0", `{"organization_id":-0.0}`),
		jsonCase("negative number passes", `{"organization_id":-5}`),
		jsonCase("negative team", `{"team_id":-3,"organization_id":1}`),
		jsonCase("negative string zero", `{"organization_id":"-5","org_id":6}`),
		jsonCase("fraction negative", `{"project_id":-2.5,"projectId":3}`),
		jsonCase("string trimmed", `{"organization_id":"  42  "}`),
		jsonCase("string tab newline", `{"organization_id":"\t42\n"}`),
		jsonCase("string plus sign", `{"organization_id":"+42"}`),
		jsonCase("string hex", `{"organization_id":"0x10","org_id":"010"}`),
		jsonCase("string float", `{"organization_id":"1.0","org_id":"1e3"}`),
		jsonCase("string empty", `{"organization_id":"","org_id":"7"}`),
		jsonCase("string unicode digits", `{"organization_id":"١٢"}`),
		jsonCase("string escaped digits", `{"organization_id":"42"}`),
		jsonCase("invalid utf8 in string value", "{\"organization_id\":\"4\xff2\",\"org_id\":3}"),
		jsonCase("invalid utf8 in other value", "{\"x\":\"\xff\xfe\",\"org_id\":3}"),
		jsonCase("invalid utf8 in key", "{\"org\xff_id\":3,\"orgId\":4}"),
		jsonCase("retired project key is ignored", `{"organization_id":1,"team_id":2,"project_id":3}`),
		jsonCase("kind priority team", `{"organization_id":1,"team_id":2}`),
		jsonCase("team only", `{"teamId":2}`),
		jsonCase("retired project key only", `{"projectId":2}`),
		jsonCase("trailing garbage", `{"organization_id":7} x`),
		jsonCase("trailing second object", `{"organization_id":7}{"organization_id":8}`),
		jsonCase("trailing whitespace", "{\"organization_id\":7}\n\t \r"),
		jsonCase("leading whitespace", " \n{\"organization_id\":7}"),
		jsonCase("bom", "\xef\xbb\xbf{\"organization_id\":7}"),
		jsonCase("trailing comma", `{"organization_id":7,}`),
		jsonCase("single quotes", `{'organization_id':7}`),
		jsonCase("unterminated", `{"organization_id":7`),
		jsonCase("unterminated string", `{"organization_id":"7}`),
		jsonCase("control char in string", "{\"organization_id\":\"7\x01\"}"),
		jsonCase("bad escape", `{"organization_id":"\q"}`),
		jsonCase("bad unicode escape", `{"organization_id":"\u12"}`),
		jsonCase("lone surrogate", `{"organization_id":"\ud800","org_id":5}`),
		jsonCase("NaN", `{"organization_id":NaN}`),
		jsonCase("leading zero number", `{"organization_id":07}`),
		jsonCase("plus number", `{"organization_id":+7}`),
		jsonCase("dot number", `{"organization_id":.7}`),
		jsonCase("top-level null", `null`),
		jsonCase("top-level array", `[{"organization_id":7}]`),
		jsonCase("top-level string", `"organization_id"`),
		jsonCase("top-level number", `7`),
		jsonCase("top-level number overflow", `1e400`),
		jsonCase("empty object", `{}`),
		jsonCase("empty body", ``),
		jsonCase("whitespace body", "   "),
		jsonCase("deep nesting ok", `{"org_id":7,"d":`+strings.Repeat("[", 9000)+strings.Repeat("]", 9000)+`}`),
		jsonCase("deep nesting too deep", `{"org_id":7,"d":`+strings.Repeat("[", 10001)+strings.Repeat("]", 10001)+`}`),
		jsonCase("deep object nesting too deep", `{"org_id":7,"d":`+strings.Repeat(`{"a":`, 10001)+"1"+strings.Repeat("}", 10001)+`}`),
		jsonCase("exactly at depth limit", strings.Repeat("[", 9999)+"{\"org_id\":1}"+strings.Repeat("]", 9999)),
		jsonCase("literal junk", `{"organization_id":tru}`),
		jsonCase("literals", `{"a":true,"b":false,"c":null,"org_id":1}`),
		jsonCase("huge string padding", `{"padding":"`+strings.Repeat("y", 900_000)+`","org_id":3}`),
		{name: "over the peek limit", contentType: "application/json", body: []byte(`{"organization_id":7,"p":"` + big + `"}`), failAfter: -1},
		{name: "exactly at the peek limit", contentType: "application/json", body: exactLimitBody(1 << 20), failAfter: -1},
		{name: "one past the peek limit", contentType: "application/json", body: exactLimitBody(1<<20 + 1), failAfter: -1},
		{name: "small peek limit", contentType: "application/json", body: []byte(`{"organization_id":7,"p":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}`), failAfter: -1, peekLimit: 16},
		{name: "failing reader", contentType: "application/json", body: []byte(`{"organization_id":7}`), failAfter: 5},
		{name: "failing reader at zero", contentType: "application/json", body: []byte(`{"organization_id":7}`), failAfter: 0},
		{name: "text/plain", contentType: "text/plain", body: []byte(`{"organization_id":7}`), failAfter: -1},
		{name: "text/plain with json param", contentType: "text/plain; x=application/json", body: []byte(`{"organization_id":7}`), failAfter: -1},
		{name: "no content type", contentType: "", body: []byte(`{"organization_id":7}`), failAfter: -1},
		{name: "vendor +json", contentType: "application/vnd.api+json", body: []byte(`{"organization_id":7}`), failAfter: -1},
		{name: "upper case json", contentType: "APPLICATION/JSON; charset=utf-8", body: []byte(`{"organization_id":7}`), failAfter: -1},
		{name: "json substring", contentType: "application/jsonx", body: []byte(`{"organization_id":7}`), failAfter: -1},
		{name: "form", contentType: "application/x-www-form-urlencoded", body: []byte(`organization_id=7`), failAfter: -1},
	}
	// Every number spelling around the int64 and float64 edges, as org id.
	for _, n := range []string{"0", "1", "-1", "0.5", "1e0", "1e-0", "10e-1", "1.00000000000000001",
		"9007199254740992", "9007199254740993.0", "4611686018427387904", "-4611686018427387904e1",
		"9.223372036854775807e18", "9.223372036854775808e18", "-9.223372036854775808e18", "1e19", "-1e19",
		"123.456e2", "5e-324", "2.2250738585072014e-308", "0e0", "-0e-0", "1E308", "1e308"} {
		cases = append(cases, jsonCase("number "+n, `{"organization_id":`+n+`,"org_id":2}`))
		cases = append(cases, jsonCase("string "+n, `{"organization_id":"`+n+`","org_id":2}`))
	}
	return cases
}

func exactLimitBody(size int) []byte {
	head := `{"organization_id":7,"p":"`
	tail := `"}`
	return []byte(head + strings.Repeat("z", size-len(head)-len(tail)) + tail)
}

type failingReader struct {
	data  []byte
	after int
	read  int
}

var errScopeRead = errors.New("scope corpus: body read failed")

func (f *failingReader) Read(p []byte) (int, error) {
	if f.read >= f.after {
		return 0, errScopeRead
	}
	n := copy(p, f.data[f.read:min(len(f.data), f.after)])
	f.read += n
	return n, nil
}

func (f *failingReader) Close() error { return nil }

type scopeOutcome struct {
	scope         requestScope
	ok            bool
	forwarded     []byte
	forwardErr    string
	hasGetBody    bool
	getBody       []byte
	contentLength int64
}

func runScope(fn func(*http.Request) (requestScope, bool), tc scopeCase) scopeOutcome {
	var body io.Reader = bytes.NewReader(tc.body)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	if tc.failAfter >= 0 {
		req.Body = &failingReader{data: tc.body, after: tc.failAfter}
	}
	if tc.contentType != "" {
		req.Header.Set("Content-Type", tc.contentType)
	}
	req.ContentLength = -7 // a sentinel: only an in-limit read may set it
	scope, ok := fn(req)
	out := scopeOutcome{scope: scope, ok: ok, contentLength: req.ContentLength, hasGetBody: req.GetBody != nil}
	fwd, err := io.ReadAll(req.Body)
	out.forwarded = fwd
	if err != nil {
		out.forwardErr = err.Error()
	}
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err == nil {
			out.getBody, _ = io.ReadAll(rc)
		}
	}
	return out
}

func compareScope(t *testing.T, tc scopeCase) {
	t.Helper()
	limit := tc.peekLimit
	if limit == 0 {
		limit = 1 << 20
	}
	setScopePeekLimit(limit)
	defer setScopePeekLimit(1 << 20)
	want := runScope(legacyScopeFromBody, tc)
	got := runScope(scopeFromBody, tc)
	if got.scope != want.scope || got.ok != want.ok {
		t.Errorf("%s: scope = %+v ok=%v, legacy = %+v ok=%v", tc.name, got.scope, got.ok, want.scope, want.ok)
	}
	if !bytes.Equal(got.forwarded, want.forwarded) || got.forwardErr != want.forwardErr {
		t.Errorf("%s: forwarded body differs (%d bytes err=%q vs legacy %d bytes err=%q)", tc.name, len(got.forwarded), got.forwardErr, len(want.forwarded), want.forwardErr)
	}
	if got.hasGetBody != want.hasGetBody || !bytes.Equal(got.getBody, want.getBody) {
		t.Errorf("%s: GetBody differs (has=%v vs legacy has=%v)", tc.name, got.hasGetBody, want.hasGetBody)
	}
	if got.contentLength != want.contentLength {
		t.Errorf("%s: ContentLength = %d, legacy = %d", tc.name, got.contentLength, want.contentLength)
	}
}

func TestScopeScanCorpusMatchesTheMapDecode(t *testing.T) {
	for _, tc := range adversarialScopeCorpus() {
		compareScope(t, tc)
	}
}

// TestScopeScanCorpusCapturedBodies runs real client bodies (Claude Code,
// omp, Codex captures) through both implementations, each as captured and
// with scope keys spliced in at the top level and as nested decoys.
func TestScopeScanCorpusCapturedBodies(t *testing.T) {
	dir := os.Getenv("TOKAMAK_SCOPE_CORPUS_DIR")
	if dir == "" {
		t.Skip("TOKAMAK_SCOPE_CORPUS_DIR not set")
	}
	n := 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		n++
		base := filepath.Base(path)
		compareScope(t, jsonCase(base, string(raw)))
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 2 && trimmed[0] == '{' {
			inner := string(trimmed[1:])
			compareScope(t, jsonCase(base+" +org", `{"org_id":"41",`+inner))
			compareScope(t, jsonCase(base+" +team decoy", `{"metadata":{"team_id":5},"organizationId":9,`+inner))
			compareScope(t, jsonCase(base+" dup last", string(trimmed[:len(trimmed)-1])+`,"organization_id":3,"organization_id":1.5,"project_id":1e2}`))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatalf("no .json bodies under %s", dir)
	}
	t.Logf("compared %d captured bodies (x4 variants)", n)
}

// FuzzScopeScanMatchesTheMapDecode lets `go test -fuzz` hunt for a body the
// two implementations disagree on. The seed corpus is the adversarial list.
func FuzzScopeScanMatchesTheMapDecode(f *testing.F) {
	for _, tc := range adversarialScopeCorpus() {
		if tc.failAfter < 0 && tc.contentType == "application/json" && len(tc.body) < 64<<10 {
			f.Add(tc.body)
		}
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		compareScope(t, scopeCase{name: fmt.Sprintf("fuzz %q", truncateForName(body)), contentType: "application/json", body: body, failAfter: -1})
	})
}

func truncateForName(b []byte) string {
	if len(b) > 80 {
		return string(b[:80]) + "..."
	}
	return string(b)
}

// syntheticAgentBody is a Claude Code-shaped body of about size bytes: a
// system prompt, tool definitions and a long message history. It stands in
// for the 50-118 KB bodies the goal measured, without committing a capture.
func syntheticAgentBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"claude-sonnet-4-5","max_tokens":32000,"stream":true,"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"0b0c7a4e-2c1e-4f6e-9f3d-1a2b3c4d5e6f\"}"},`)
	b.WriteString(`"system":[{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral"}}],"tools":[`)
	for i := 0; i < 20; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"name":"tool_%d","description":"%s","input_schema":{"type":"object","properties":{"path":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":2000}},"required":["path"]}}`, i, strings.Repeat("Reads a file. ", 30))
	}
	b.WriteString(`],"messages":[`)
	for i := 0; b.Len() < size-200; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `{"role":"%s","content":[{"type":"text","text":"%s é中 \"quoted\" %d %f"}]}`, role, strings.Repeat("lorem ipsum dolor ", 40), i, math.Pi*float64(i))
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func BenchmarkScopeFromBody(b *testing.B) {
	for _, size := range []int{50 << 10, 118 << 10} {
		body := syntheticAgentBody(size)
		for _, impl := range []struct {
			name string
			fn   func(*http.Request) (requestScope, bool)
		}{{"legacy", legacyScopeFromBody}, {"current", scopeFromBody}} {
			b.Run(impl.name+"/"+strconv.Itoa(len(body)>>10)+"KiB", func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for i := 0; i < b.N; i++ {
					req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					impl.fn(req)
				}
			})
		}
	}
}
