package modelgate

import (
	"encoding/json"
	"strings"
	"testing"

	"tokamak/core/internal/handlers/passthrough"
)

func TestPeekModelAgreesWithTheDecoderOrRefuses(t *testing.T) {
	cases := []struct {
		body string
		want string
		ok   bool
	}{
		{`{"model":"ghost/model","messages":[]}`, "ghost/model", true},
		{`  {"messages":[{"role":"user","content":"a \"model\": \"x\" {[}"}],"model" : "late"}  `, "late", true},
		{`{"Model":"folded"}`, "folded", true},
		{`{"MODEL":"a","model":"b"}`, "b", true},                                 // the last one wins, as in the decoder walk
		{`{"model":"a","x":{"model":"nested"},"y":[1,2,{"z":null}]}`, "a", true}, // nested keys are not top-level
		{`{"model":" padded "}`, " padded ", true},
		{`{"n":-1.5e3,"stream":true,"t":false,"u":null,"model":"m"}`, "m", true},
		{`{"model":"m","s":"back\\\\slash"}`, "m", true}, // an escaped backslash elsewhere is fine
		// Refused: the decoder could read these differently, or they carry no model.
		{`{"mod\u0065l":"escaped-key"}`, "", false},
		{`{"model":"esc\"aped"}`, "", false},
		{`{"model":null}`, "", false},
		{`{"model":42}`, "", false},
		{`{"model":"a","model":7}`, "", false},
		{`{"messages":[]}`, "", false},
		{`{}`, "", false},
		{`[{"model":"x"}]`, "", false},
		{`{"model":"x"} trailing`, "", false},
		{`{"model":"x",}`, "", false},
		{`{"model":"x"`, "", false},
		{`{"model":"unterminated}`, "", false},
		{"{\"model\":\"ctl\x01\"}", "", false},
		{``, "", false},
	}
	for _, tc := range cases {
		got, ok := peekModel([]byte(tc.body))
		if ok != tc.ok || got != tc.want {
			t.Fatalf("peekModel(%s) = (%q, %v), want (%q, %v)", tc.body, got, ok, tc.want, tc.ok)
		}
		if ok && json.Valid([]byte(tc.body)) && passthrough.ModelOf([]byte(tc.body)) != got {
			t.Fatalf("peekModel(%s) = %q disagrees with ModelOf = %q", tc.body, got, passthrough.ModelOf([]byte(tc.body)))
		}
	}
}

// FuzzPeekModel: whenever peekModel answers for a valid JSON body, it answers
// exactly what the decoder walk reads.
func FuzzPeekModel(f *testing.F) {
	for _, seed := range []string{
		`{"model":"a"}`, `{"messages":[{"content":"x"}],"model":"b"}`, `{"Model":"c","model":"d"}`,
		`{"model":"e","tools":[{"function":{"name":"model"}}]}`, `{"a":"\\","model":"f"}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) {
		got, ok := peekModel([]byte(body))
		if !ok || !json.Valid([]byte(body)) {
			return
		}
		if want := passthrough.ModelOf([]byte(body)); want != got {
			t.Fatalf("peekModel(%q) = %q, ModelOf = %q", body, got, want)
		}
	})
}

func BenchmarkPeekModelVersusFullPath(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"messages":[`)
	for sb.Len() < 50<<10 {
		sb.WriteString(`{"role":"user","content":"lorem ipsum dolor sit amet \"quoted\" é"},`)
	}
	sb.WriteString(`{"role":"user","content":"end"}],"model":"ghost/model","max_tokens":16}`)
	raw := []byte(sb.String())
	b.Run("peek", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(raw)))
		for i := 0; i < b.N; i++ {
			if m, ok := peekModel(raw); !ok || m != "ghost/model" {
				b.Fatal(m, ok)
			}
		}
	})
	b.Run("valid+modelof", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(raw)))
		for i := 0; i < b.N; i++ {
			if !passthrough.IsJSONObject(raw) || passthrough.ModelOf(raw) != "ghost/model" {
				b.Fatal("full path")
			}
		}
	})
}
