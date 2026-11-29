package modelrepo

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceNULEscapes(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"b"}`:                `{"a":"b"}`,
		`{"a":"x\u0000y"}`:         `{"a":"x\ufffdy"}`,
		`{"a":"x\\u0000y"}`:        `{"a":"x\\u0000y"}`,
		`{"a":"x\\\u0000y"}`:       `{"a":"x\\\ufffdy"}`,
		`{"a\u0000":["\u0000",1]}`: `{"a\ufffd":["\ufffd",1]}`,
		`{"a":"\"\u0000"}`:         `{"a":"\"\ufffd"}`,
		`{"a":"\u00001"}`:          `{"a":"\ufffd1"}`,
	} {
		got := replaceNULEscapes(json.RawMessage(in))
		require.Equal(t, want, string(got), in)
		require.True(t, json.Valid(got), in)
	}
}
