package airwallexgw

import (
	"fmt"
	"testing"
	"tokamak/billing/internal/domain/billing"
)

func TestProviderErrorCodeDoesNotDependOnMessage(t *testing.T) {
	err := providerError("confirm HTTP 400 misleading", 400, []byte(`{"code":"card_declined","message":"HTTP 500 other_code"}`), nil)
	pe := billing.AsProtocolError(err)
	if pe == nil || !pe.Terminal || pe.Retryable {
		t.Fatalf("protocol classification lost: %v", err)
	}
	pe.Message = "localized diagnostic with no status or code"
	if got := apiErrorCode(fmt.Errorf("outer: %w", err)); got != "card_declined" {
		t.Fatalf("lost structured code: %q", got)
	}
	if got := apiErrorCode(&billing.ProtocolError{Message: "HTTP 400 card_declined"}); got != "" {
		t.Fatalf("trusted unstructured text: %q", got)
	}
	if got := apiErrorCode(providerError("confirm", 400, []byte(`{"message":"HTTP 400 card_declined"}`), nil)); got != "" {
		t.Fatalf("inferred missing code: %q", got)
	}
	if pe := billing.AsProtocolError(providerError("read", 503, []byte(`{"code":"temporarily_unavailable"}`), nil)); pe == nil || !pe.Retryable || pe.Terminal {
		t.Fatalf("retry classification lost: %+v", pe)
	}
}
