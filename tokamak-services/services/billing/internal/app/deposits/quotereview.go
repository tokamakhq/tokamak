package deposits

import (
	"context"
	"strings"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

type QuoteRequest struct {
	SubjectID   string
	Amount      string
	Currency    string
	ClientOpKey string
}

type QuoteResponse struct {
	Quote     quoteDTO `json:"quote"`
	ReviewID  string   `json:"review_id"`
	DepositID string   `json:"deposit_id,omitempty"`
	Replayed  bool     `json:"replayed"`
}

// Quote has no provider calls or financial writes. Recovery reads the original
// quote before consulting today's schedule, including after a lost POST response.
func (s *Service) Quote(ctx context.Context, req QuoteRequest) (QuoteResponse, error) {
	if err := billing.ValidateSubjectID(req.SubjectID); err != nil {
		return QuoteResponse{}, err
	}
	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currency == "" {
		currency = s.cfg.Currency
	}
	if currency != s.cfg.Currency {
		return QuoteResponse{}, billing.ErrInvalidRequest("unsupported quote currency")
	}
	key := strings.TrimSpace(req.ClientOpKey)
	if len(key) > 255 {
		return QuoteResponse{}, billing.ErrInvalidRequest("client_operation_key must be at most 255 characters")
	}
	if key != "" {
		reader, ok := s.store.(billing.PurchaseQuoteReader)
		if !ok {
			return QuoteResponse{}, billing.ErrInternal("purchase quote recovery unavailable", nil)
		}
		dep, err := reader.ReadPurchaseQuote(ctx, req.SubjectID, key)
		if err != nil {
			return QuoteResponse{}, err
		}
		if dep != nil {
			amount, err := money.Parse(strings.TrimSpace(req.Amount))
			if err != nil || amount != dep.Quote.PrincipalAmount || currency != dep.Quote.Currency {
				return QuoteResponse{}, billing.ErrPurchaseKeyConflict(key)
			}
			return QuoteResponse{Quote: quoteToDTO(dep.Quote, minorScaleOf(dep.Quote)),
				ReviewID: billing.QuoteReviewID(req.SubjectID, dep.Quote), DepositID: dep.DepositID, Replayed: true}, nil
		}
	}
	_, _, quote, err := s.quoteFor(ctx, req.SubjectID, currency, req.Amount, s.now())
	if err != nil {
		return QuoteResponse{}, err
	}
	return QuoteResponse{Quote: quoteToDTO(quote, minorScaleOf(quote)), ReviewID: billing.QuoteReviewID(req.SubjectID, quote)}, nil
}
