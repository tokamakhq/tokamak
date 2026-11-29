package inference

import "testing"

func TestUsageScanner_ReadsDurationUsage(t *testing.T) {
	s := newUsageScanner("application/json")
	_, _ = s.Write([]byte(`{"text":"hi","usage":{"type":"duration","seconds":2.4}}`))
	u := s.Usage()
	if !u.Found || u.AudioSeconds != 3 {
		t.Fatalf("duration usage: found=%v seconds=%d, want found and 3", u.Found, u.AudioSeconds)
	}

	sse := newUsageScanner("text/event-stream")
	_, _ = sse.Write([]byte("data: {\"type\":\"transcript.text.delta\",\"delta\":\"hi\"}\n\n" +
		"data: {\"type\":\"transcript.text.done\",\"text\":\"hi\",\"usage\":{\"type\":\"duration\",\"seconds\":3}}\n\ndata: [DONE]\n\n"))
	u = sse.Usage()
	if !u.Found || u.AudioSeconds != 3 {
		t.Fatalf("streamed duration usage: found=%v seconds=%d, want found and 3", u.Found, u.AudioSeconds)
	}
}
