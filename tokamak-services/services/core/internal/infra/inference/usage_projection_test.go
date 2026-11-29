package inference

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestLargeResponsesTerminalAndMultilineUsage(t *testing.T) {
	for _, middle := range []string{"", "\ndata: "} {
		s := newUsageScanner("text/event-stream")
		body := `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"text":"` + strings.Repeat("x", 3<<20) + `"}],` + middle + `"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80},"output_tokens":25}}}` + "\n\n"
		for pos := 0; pos < len(body); {
			end := pos + 137
			if end > len(body) {
				end = len(body)
			}
			_, err := s.Write([]byte(body[pos:end]))
			require.NoError(t, err)
			pos = end
		}
		u := s.Usage()
		require.True(t, u.Found)
		require.Equal(t, 20, u.PromptTokens)
		require.Equal(t, 80, u.CacheReadTokens)
		require.Equal(t, 25, u.CompletionTokens)
		require.Equal(t, "completed", u.FinishReason)
	}
}

func TestNestedUsageCannotImpersonateEnvelope(t *testing.T) {
	s := newUsageScanner("application/json")
	_, err := s.Write([]byte(`{"output":[{"usage":{"input_tokens":999}}],"padding":"` + strings.Repeat("x", 2<<20) + `"}`))
	require.NoError(t, err)
	require.False(t, s.Usage().Found)
	require.Less(t, s.projection.out.Len(), 1024)
}

// An Images API answer evidences its work with the images: the projection
// counts the top-level data[] members without retaining them, and a response
// with images is Found even when the upstream sent no usage block.
func TestImagesAreCountedFromTheDataArray(t *testing.T) {
	s := newUsageScanner("application/json")
	body := `{"created":1791024000,"data":[{"b64_json":"` + strings.Repeat("A", 2<<20) + `","revised_prompt":"x"},{"b64_json":"QUJD"}],"usage":{"input_tokens":31,"output_tokens":4160,"total_tokens":4191,"input_tokens_details":{"text_tokens":31,"image_tokens":0}}}`
	for pos := 0; pos < len(body); {
		end := pos + 4099
		if end > len(body) {
			end = len(body)
		}
		_, err := s.Write([]byte(body[pos:end]))
		require.NoError(t, err)
		pos = end
	}
	u := s.Usage()
	require.True(t, u.Found)
	require.Equal(t, 2, u.Images)
	require.Equal(t, 31, u.PromptTokens)
	require.Equal(t, 4160, u.CompletionTokens)
	require.Less(t, s.projection.out.Len(), 1024, "the image bytes are not retained")

	noUsage := newUsageScanner("application/json")
	_, err := noUsage.Write([]byte(`{"created":1,"data":[{"url":"https://x/y.png"}]}`))
	require.NoError(t, err)
	require.True(t, noUsage.Usage().Found, "images are the evidence when no usage block is sent")
	require.Equal(t, 1, noUsage.Usage().Images)

	nested := newUsageScanner("application/json")
	_, err = nested.Write([]byte(`{"output":[{"data":[1,2,3]}],"result":{"data":[{"a":1}]}}`))
	require.NoError(t, err)
	require.Equal(t, 0, nested.Usage().Images, "only the envelope's own data array counts")
}
