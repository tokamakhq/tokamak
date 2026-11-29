package trafficlimit

import "testing"

func TestSystemOneTokenReservation_BoundsFromTheQuestions(t *testing.T) {
	body := `{"model":"jev-latest","state":"Help! My payouts have been failing for 3 days.","questions":{"is_urgent":{"type":"noul","instructions":"Does this convey urgency?"},"department":{"type":"choice","instructions":"Which team?","criteria":{"billing":"Payments","technical":"Bugs","sales":null}}}}`
	got := SystemOneTokenReservation([]byte(body))
	if got <= int64(len(body)) {
		t.Fatalf("reservation %d must exceed the body's own %d bytes", got, len(body))
	}
	questions := `{"is_urgent":{"type":"noul","instructions":"Does this convey urgency?"},"department":{"type":"choice","instructions":"Which team?","criteria":{"billing":"Payments","technical":"Bugs","sales":null}}}`
	want := int64(len(body)) + 2*int64(len(questions)) + 2*64
	if got != want {
		t.Fatalf("reservation = %d, want %d (body + 2×questions + 64 per question)", got, want)
	}
	// The generic estimator refuses the same body: no max_tokens.
	if TokenReservation([]byte(body)) != -1 {
		t.Fatal("the generic estimator must still treat a System One body as unbounded")
	}
}

func TestSystemOneTokenReservation_RefusesWhatItCannotBound(t *testing.T) {
	for name, body := range map[string]string{
		"not json":         `not json`,
		"no questions":     `{"model":"jev-latest","state":"x"}`,
		"empty questions":  `{"model":"jev-latest","state":"x","questions":{}}`,
		"questions array":  `{"model":"jev-latest","state":"x","questions":[{"type":"noul"}]}`,
		"multimodal state": `{"model":"jev-latest","state":{"image_url":"https://x"},"questions":{"q":{"type":"noul","instructions":"?"}}}`,
		"document block":   `{"model":"jev-latest","state":{"document":{"data":"…"}},"questions":{"q":{"type":"noul","instructions":"?"}}}`,
	} {
		if got := SystemOneTokenReservation([]byte(body)); got != -1 {
			t.Errorf("%s: reservation = %d, want -1", name, got)
		}
	}
}

func TestTokenReservationForDialect_RoutesSystemOneAtBothLayers(t *testing.T) {
	body := []byte(`{"model":"jev-latest","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`)
	want := SystemOneTokenReservation(body)
	if want <= 0 {
		t.Fatalf("fixture must be boundable, got %d", want)
	}
	// The inbound route (traffic guard) and the upstream suffix (passthrough
	// capacity reservation) must agree, or the request is bounded at one layer
	// and refused as unbounded at the other.
	for _, path := range []string{"/v1/systemone", "/systemone", "/systemone/"} {
		if got := TokenReservationForDialect(path, body); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
	}
	for _, path := range []string{"/v1/chat/completions", "/messages", "/responses", ""} {
		if got := TokenReservationForDialect(path, body); got != -1 {
			t.Errorf("%s: %d, want -1 from the generic estimator (no max_tokens)", path, got)
		}
	}
}
