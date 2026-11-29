package billing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// PurchaseQuoteReader recovers a purchase's immutable quote without creating or
// re-driving any provider object. A missing scoped operation returns nil.
type PurchaseQuoteReader interface {
	ReadPurchaseQuote(context.Context, string, string) (*Deposit, error)
}

// QuoteReviewID binds the displayed economic terms to the resolved payer. It is
// an optimistic concurrency check, not an authorization token. QuotedAt is
// deliberately excluded: another quote at the same price needs no new consent.
func QuoteReviewID(subjectID string, q FeeQuote) string {
	raw, _ := json.Marshal([]any{"customer-quote-v1", subjectID, q.ScheduleID,
		q.Currency, q.PrincipalMinor, q.FeeMinor, q.TaxMinor, q.GrossMinor,
		q.PrincipalAmount.String(), q.MinorUnitScale})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidateQuoteReview runs only for a newly claimed purchase, before commit.
// Existing operations replay their original quote/body under the existing key.
// Empty preserves older clients and unattended auto top-up contracts.
func ValidateQuoteReview(subjectID string, q FeeQuote, reviewedID string) error {
	if reviewedID == "" || reviewedID == QuoteReviewID(subjectID, q) {
		return nil
	}
	return &ProtocolError{
		Code: "reviewed_quote_changed", Status: http.StatusUnprocessableEntity,
		Message: "The payer or price changed. Review the current quote before paying. This attempt created no purchase.",
		Rule:    "customer-quote-review", NoStore: true,
	}
}
