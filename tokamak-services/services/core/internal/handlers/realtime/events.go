package realtime

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// Event helpers. Frames are relayed as the bytes they arrived as; only the
// few events core acts on are decoded, and only those core must change
// (session.update, response.create) are re-encoded.

// envelope is the part of every event core reads.
type envelope struct {
	Type    string `json:"type"`
	EventID string `json:"event_id,omitempty"`
}

func eventType(raw []byte) (envelope, error) {
	var e envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return envelope{}, fmt.Errorf("realtime: an event must be a JSON object with a type: %w", err)
	}
	return e, nil
}

// errorEvent is an OpenAI realtime `error` server event.
func errorEvent(errType, code, message, param, eventID string) []byte {
	type body struct {
		Type    string  `json:"type"`
		Code    *string `json:"code"`
		Message string  `json:"message"`
		Param   *string `json:"param"`
		EventID *string `json:"event_id"`
	}
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	raw, _ := json.Marshal(struct {
		Type  string `json:"type"`
		Error body   `json:"error"`
	}{Type: "error", Error: body{Type: errType, Code: opt(code), Message: message, Param: opt(param), EventID: opt(eventID)}})
	return raw
}

// object is a decoded JSON object that is re-encoded with every key it
// arrived with, so a field core does not know about is never dropped.
type object map[string]any

func decodeObject(raw []byte) (object, error) {
	var o object
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	return o, nil
}

func (o object) child(key string) object {
	if o == nil {
		return nil
	}
	if v, ok := o[key].(map[string]any); ok {
		return object(v)
	}
	return nil
}

// ensureChild returns o[key] as an object, creating it when absent.
func (o object) ensureChild(key string) object {
	if c := o.child(key); c != nil {
		return c
	}
	c := map[string]any{}
	o[key] = c
	return object(c)
}

func (o object) str(key string) string {
	if o == nil {
		return ""
	}
	s, _ := o[key].(string)
	return s
}

// capTokens reads a max_output_tokens value: a number, or "inf" / absent,
// which mean unbounded. It answers the value to send: the smaller of the
// caller's and cap.
func capTokens(v any, cap int) int {
	switch n := v.(type) {
	case float64:
		if n >= 1 && n < float64(cap) {
			return int(n)
		}
	}
	return cap
}

// audioBytes is how many bytes of audio a base64 payload carries.
func audioBytes(b64 string) int64 {
	if b64 == "" {
		return 0
	}
	return int64(base64.StdEncoding.DecodedLen(len(b64)))
}

// bytesPerSecond is the input format's rate: 16-bit PCM at its sample rate,
// or 8 kHz G.711 (one byte a sample). A PCM rate above 24 kHz, the only one
// OpenAI decodes, is taken as 24 kHz: a larger figure would only shorten the
// bound.
func bytesPerSecond(format object) int64 {
	switch format.str("type") {
	case "audio/pcmu", "audio/pcma":
		return 8000
	}
	rate := int64(24000)
	if r, ok := format["rate"].(float64); ok && r > 0 && r < 24000 {
		rate = int64(r)
	}
	return rate * 2
}
