package model

import "testing"

// A price is billable only when it carries every unit admission requires of
// the requests the offering serves, never because it carries some line, and
// the dialect is the offering's own, never read off its price.
func TestPricesRequiredUnits(t *testing.T) {
	line := func(u PriceUnit) PriceLine { return PriceLine{Unit: u, Amount: 1, Currency: "USD"} }
	lines := func(us ...PriceUnit) []PriceLine {
		out := []PriceLine{}
		for _, u := range us {
			out = append(out, line(u))
		}
		return out
	}
	realtime := lines(Per1KPromptTokens, Per1KCompletionTokens, Per1KAudioInputTokens, Per1KAudioOutputTokens)
	for name, tc := range map[string]struct {
		dialect ServedDialect
		lines   []PriceLine
		want    bool
	}{
		"text: none":                    {ServedText, nil, false},
		"text: per_request only":        {ServedText, lines(PerRequest), false},
		"text: per_image only":          {ServedText, lines(PerImage), false},
		"text: audio seconds only":      {ServedText, lines(Per1KAudioInputSeconds), false},
		"text: prompt only":             {ServedText, lines(Per1KPromptTokens), false},
		"text: completion only":         {ServedText, lines(Per1KCompletionTokens), false},
		"text: prompt and completion":   {ServedText, lines(Per1KPromptTokens, Per1KCompletionTokens), true},
		"text: cache read + completion": {ServedText, lines(Per1KCacheReadTokens, Per1KCompletionTokens), true},
		"images: per_image":             {ServedImages, lines(PerImage), true},
		"images: per_request":           {ServedImages, lines(PerRequest), true},
		"images: tokens only":           {ServedImages, lines(Per1KPromptTokens, Per1KCompletionTokens), false},
		"transcription: audio seconds":  {ServedTranscription, lines(Per1KAudioInputSeconds), true},
		"transcription: tokens only":    {ServedTranscription, lines(Per1KPromptTokens, Per1KCompletionTokens), false},
		"realtime: all four":            {ServedRealtime, realtime, true},
		"realtime: text rates only":     {ServedRealtime, lines(Per1KPromptTokens, Per1KCompletionTokens), false},
		"realtime: audio rates only":    {ServedRealtime, lines(Per1KAudioInputTokens, Per1KAudioOutputTokens), false},
		"web tools: per_web_search":     {ServedWebTools, lines(PerWebSearch), true},
		"web tools: per_request":        {ServedWebTools, lines(PerRequest), true},
		"web tools: tokens only":        {ServedWebTools, lines(Per1KPromptTokens, Per1KCompletionTokens), false},
		// The ceiling refuses a whole price that carries a unit this build
		// cannot price, so the required units beside it price nothing.
		"text: required units and an unknown one":   {ServedText, lines(Per1KPromptTokens, Per1KCompletionTokens, "per_1k_future_tokens"), false},
		"images: per_image and an unknown one":      {ServedImages, lines(PerImage, "per_quantum_flux"), false},
		"transcription: seconds and an unknown one": {ServedTranscription, lines(Per1KAudioInputSeconds, "per_quantum_flux"), false},
	} {
		if got := PricesRequiredUnits(tc.dialect, Pricing{Lines: tc.lines}); got != tc.want {
			t.Errorf("%s: PricesRequiredUnits = %v; want %v", name, got, tc.want)
		}
	}
}

// An offering is judged for the dialect it serves: a text model priced
// per_image only is not billable, an image model priced per_request only is.
func TestBillableJudgesTheServedDialect(t *testing.T) {
	perImage := Pricing{Lines: []PriceLine{{Unit: PerImage, Amount: 1, Currency: "USD"}}}
	perRequest := Pricing{Lines: []PriceLine{{Unit: PerRequest, Amount: 1, Currency: "USD"}}}
	text := &ProviderModel{ModelPublicID: "acme/chat", ProviderOriginalModelID: "chat", Category: "legacy", Pricing: perImage}
	if text.ServedDialect() != ServedText || text.Billable() {
		t.Fatalf("text model priced per_image only: dialect %s, billable %v; want text, not billable", text.ServedDialect(), text.Billable())
	}
	image := &ProviderModel{ModelPublicID: "acme/draw", ProviderOriginalModelID: "draw", Category: "Image Generation", Pricing: perRequest}
	if image.ServedDialect() != ServedImages || !image.Billable() {
		t.Fatalf("image model priced per_request only: dialect %s, billable %v; want images, billable", image.ServedDialect(), image.Billable())
	}
	for id, want := range map[string]ServedDialect{
		"gpt-image-1":                ServedImages,
		"openai/dall-e-3":            ServedImages,
		"whisper-1":                  ServedTranscription,
		"gpt-4o-mini-transcribe":     ServedTranscription,
		"gpt-realtime-whisper":       ServedTranscription,
		"openai/gpt-live-transcribe": ServedTranscription,
		"gpt-realtime":               ServedRealtime,
		"gpt-4o-mini-tts":            ServedRealtime,
		"gpt-4o":                     ServedText,
	} {
		if got := (&ProviderModel{ProviderOriginalModelID: id, ModelPublicID: "acme/x"}).ServedDialect(); got != want {
			t.Errorf("%s: ServedDialect = %s; want %s", id, got, want)
		}
	}
	// A realtime model priced on text lines alone is refused by realtime
	// admission, so it is not billable either.
	voice := &ProviderModel{ProviderOriginalModelID: "gpt-realtime", Pricing: Pricing{Lines: []PriceLine{
		{Unit: Per1KPromptTokens, Amount: 1, Currency: "USD"}, {Unit: Per1KCompletionTokens, Amount: 1, Currency: "USD"}}}}
	if voice.Billable() {
		t.Fatal("a realtime model with no audio rates is billable")
	}
	// Realtime Whisper is admitted as a transcription (audio seconds), so a
	// seconds rate alone makes it billable and the Realtime token set does
	// not.
	seconds := Pricing{Lines: []PriceLine{{Unit: Per1KAudioInputSeconds, Amount: 1, Currency: "USD"}}}
	whisper := &ProviderModel{ProviderOriginalModelID: "gpt-realtime-whisper", ModelPublicID: "openai/gpt-realtime-whisper", Pricing: seconds}
	if !whisper.Billable() {
		t.Fatal("gpt-realtime-whisper priced per audio second is not billable")
	}
	whisper.Pricing = Pricing{Lines: []PriceLine{
		{Unit: Per1KPromptTokens, Amount: 1, Currency: "USD"}, {Unit: Per1KCompletionTokens, Amount: 1, Currency: "USD"},
		{Unit: Per1KAudioInputTokens, Amount: 1, Currency: "USD"}, {Unit: Per1KAudioOutputTokens, Amount: 1, Currency: "USD"}}}
	if whisper.Billable() {
		t.Fatal("gpt-realtime-whisper priced on Realtime tokens alone is billable")
	}
}

// TestServedDialectAt_DurationPriceIsTranscription: a model whose id names no
// dialect (nova-3) is a transcription model when its price bills audio
// seconds, the unit the transcription endpoint admits it on, and the voice
// listing reads the same rule; a text price keeps it text.
func TestServedDialectAt_DurationPriceIsTranscription(t *testing.T) {
	seconds := Pricing{Lines: []PriceLine{{Unit: Per1KAudioInputSeconds, Amount: 1, Currency: "USD"}}}
	nova := &ProviderModel{ProviderOriginalModelID: "nova-3", ModelPublicID: "deepgram/nova-3", Category: "Chat", Pricing: seconds}
	if got := nova.ServedDialect(); got != ServedTranscription || !nova.Billable() || !IsVoiceModel(nova) {
		t.Fatalf("nova-3 priced per audio second: dialect %s, billable %v, voice %v; want transcription, billable, voice", got, nova.Billable(), IsVoiceModel(nova))
	}
	if !AdmissionBillable(&ProviderModel{ProviderOriginalModelID: "nova-3", ModelPublicID: "deepgram/nova-3"}, []*ProviderModel{{ID: 9, Active: true, ProviderOriginalModelID: "nova-3", Pricing: seconds}}) {
		t.Fatal("an unpriced nova-3 row borrowing its upstream's per-second key rate is not admission-billable")
	}
	if got := (&ProviderModel{ProviderOriginalModelID: "nova-3"}).ServedDialectAt(Pricing{}); got != ServedText {
		t.Fatalf("unpriced nova-3: dialect %s; want text", got)
	}
}

// TestAdmissionBillable_DialectIsTheOfferingsOwn: the dialect is decided by
// the offering itself, its own price or, when it has none, the rows of its
// own upstream id; the key's combined rate only prices the units. An
// unpriced nova-3 next to a per-second nova-3 row of another provider is a
// transcription offering and billable; an unpriced chat-x under a key where
// only nova-3 carries a per-second rate stays text and unpriced.
func TestAdmissionBillable_DialectIsTheOfferingsOwn(t *testing.T) {
	seconds := Pricing{Lines: []PriceLine{line(Per1KAudioInputSeconds, 1)}}
	priced := &ProviderModel{ID: 1, Active: true, ProviderID: 1, ProviderOriginalModelID: "nova-3", ModelPublicID: "speech", Pricing: seconds}

	sameUpstream := &ProviderModel{ID: 2, Active: true, ProviderID: 2, ProviderOriginalModelID: "nova-3", ModelPublicID: "speech"}
	if got := DialectPrice(sameUpstream, []*ProviderModel{priced, sameUpstream}); !PricesAudioSeconds(got) {
		t.Fatalf("same-upstream dialect price %+v; want nova-3's per-second rate", got)
	}
	if !AdmissionBillable(sameUpstream, []*ProviderModel{priced, sameUpstream}) {
		t.Fatal("an unpriced nova-3 row whose upstream is priced per second is not billable")
	}

	chat := &ProviderModel{ID: 3, Active: true, ProviderID: 3, ProviderOriginalModelID: "chat-x", ModelPublicID: "speech"}
	if got := chat.ServedDialectAt(DialectPrice(chat, []*ProviderModel{priced, chat})); got != ServedText {
		t.Fatalf("unpriced chat-x under a key nova-3 prices per second: dialect %s; want text", got)
	}
	if AdmissionBillable(chat, []*ProviderModel{priced, chat}) {
		t.Fatal("another upstream's per-second tariff made an unpriced chat-x billable")
	}

	// Two rows with no upstream id share no upstream evidence: an empty id
	// is not "the same upstream", so the per-second row's tariff does not
	// make the unpriced one transcription.
	noIDPriced := &ProviderModel{ID: 4, Active: true, ProviderID: 4, ModelPublicID: "speech", Pricing: seconds}
	noIDUnpriced := &ProviderModel{ID: 5, Active: true, ProviderID: 5, ModelPublicID: "speech"}
	rows := []*ProviderModel{noIDPriced, noIDUnpriced}
	if got := noIDUnpriced.ServedDialectAt(DialectPrice(noIDUnpriced, rows)); got != ServedText {
		t.Fatalf("unpriced row with no upstream id beside a per-second row with none: dialect %s; want text", got)
	}
	if AdmissionBillable(noIDUnpriced, rows) {
		t.Fatal("a per-second row with no upstream id made an unpriced row with none billable")
	}
}
