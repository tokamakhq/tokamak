package audio

import (
	"bytes"
	"encoding/binary"
	"mime/multipart"
	"testing"

	"github.com/stretchr/testify/require"
)

func wavHeader(sampleRate, channels, bits int) []byte {
	h := make([]byte, 44)
	copy(h[0:4], "RIFF")
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	binary.LittleEndian.PutUint32(h[16:20], 16)
	binary.LittleEndian.PutUint16(h[20:22], 1)
	binary.LittleEndian.PutUint16(h[22:24], uint16(channels))
	binary.LittleEndian.PutUint16(h[34:36], uint16(bits))
	copy(h[36:40], "data")
	block := channels * bits / 8
	binary.LittleEndian.PutUint32(h[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(h[28:32], uint32(sampleRate*block))
	binary.LittleEndian.PutUint16(h[32:34], uint16(block))
	return h
}

func form(t *testing.T, fields map[string]string, file []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		require.NoError(t, w.WriteField(k, v))
	}
	fw, err := w.CreateFormFile("file", "a.wav")
	require.NoError(t, err)
	_, _ = fw.Write(file)
	require.NoError(t, w.Close())
	return buf.Bytes(), w.Boundary()
}

func TestDurationBound(t *testing.T) {
	// 2.4 s of 16 kHz mono PCM: upstream bills 3 s, the bound is 4.
	pcm := append(wavHeader(16000, 1, 16), make([]byte, 2*16000*2400/1000)...)
	require.EqualValues(t, 4, durationBound(pcm))
	// A header whose byte rate does not follow from its frame states nothing.
	bad := append([]byte(nil), pcm...)
	binary.LittleEndian.PutUint32(bad[28:32], 10_000_000)
	require.Zero(t, durationBound(bad))
	// Not audio at all: no bound.
	require.Zero(t, durationBound([]byte("ID3 not really")))
}

func TestParseTranscriptionForm(t *testing.T) {
	body, boundary := form(t, map[string]string{"model": "gpt-transcribe", "response_format": "text", "prompt": "names"},
		append(wavHeader(24000, 1, 16), make([]byte, 48000)...))
	req, err := parseTranscriptionForm(body, boundary)
	require.NoError(t, err)
	require.Equal(t, "gpt-transcribe", req.Model)
	require.Equal(t, "text", req.ResponseFormat)
	require.Equal(t, "names", req.Prompt)
	require.EqualValues(t, 2, req.MaxSeconds) // 1 s of audio, plus one

	_, err = parseTranscriptionForm([]byte("not a form"), boundary)
	require.Error(t, err)
}

func TestTextFilterRendersTheTranscript(t *testing.T) {
	status, body := textFilter{}.Body(200, []byte(`{"text":"Hello there.","usage":{"type":"duration","seconds":3}}`))
	require.Equal(t, 200, status)
	require.Equal(t, "Hello there.\n", string(body))
	status, body = textFilter{}.Body(400, []byte(`{"error":{}}`))
	require.Equal(t, 400, status)
	require.Equal(t, `{"error":{}}`, string(body))
}

func TestParseTranscriptionForm_RefusesARepeatedStreamField(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("model", "gpt-transcribe"))
	require.NoError(t, w.WriteField("stream", "true"))
	require.NoError(t, w.WriteField("stream", "false"))
	fw, err := w.CreateFormFile("file", "a.wav")
	require.NoError(t, err)
	_, _ = fw.Write(append(wavHeader(24000, 1, 16), make([]byte, 48000)...))
	require.NoError(t, w.Close())
	_, err = parseTranscriptionForm(buf.Bytes(), w.Boundary())
	require.ErrorContains(t, err, "more than once")
}

// Realtime-only transcription models are refused on the file endpoint, where
// OpenAI answers them 404 "Invalid URL".
func TestRealtimeOnlyModels(t *testing.T) {
	for _, m := range []string{"gpt-live-transcribe", "gpt-realtime-whisper", "openai/gpt-realtime-2.1-mini", "GPT-Live-Transcribe"} {
		require.True(t, realtimeOnly(m), m)
	}
	for _, m := range []string{"gpt-transcribe", "openai/gpt-transcribe", "whisper-1", "gpt-4o-transcribe"} {
		require.False(t, realtimeOnly(m), m)
	}
}
