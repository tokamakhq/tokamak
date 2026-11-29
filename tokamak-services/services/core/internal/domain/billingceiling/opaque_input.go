package billingceiling

// defaultOpaqueInputEnvelopeTokens reserves room for provider-side framing and injected
// instructions that do not appear in the forwarded JSON. A percentage alone
// approaches zero for small requests: the staging incident priced 37 input
// tokens while the provider reported 133. Another adapter reported 310.
//
// This is a conservative allowance, not a tokenizer or a guarantee about an
// arbitrary provider's hidden prompt. The context cap, additional percentage
// margin, and durable overage breaker still apply. Adapters injecting larger
// prompts need their own explicit bound; clearing a breaker is still reviewed.
const defaultOpaqueInputEnvelopeTokens int64 = 1024

func (c Config) inputEnvelopeTokens(bytes int64) int64 {
	if bytes > 0 {
		if c.OpaqueInputEnvelopeTokens != 0 {
			return c.OpaqueInputEnvelopeTokens
		}
		return defaultOpaqueInputEnvelopeTokens
	}
	return 0
}
