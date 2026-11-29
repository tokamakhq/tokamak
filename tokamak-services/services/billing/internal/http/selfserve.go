package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// BillingConfigAPI is GET /v1/billing/config: how this deployment takes cards.
//
// Mounted whenever the gateway surface is, with or without a payment
// credential, because a web client needs ONE place to learn whether to render
// an in-page form or a redirect button — and "no key" is an answer
// (publishable_key "").
type BillingConfigAPI struct {
	Config   selfServeConfig
	Currency string
	// Providers is the configured registry, nil when no provider is configured.
	Providers *billing.ProviderRegistry
	// ClientConfig renders one provider's per-client configuration (MP-11); the
	// server wires it because the config is the adapter's business.
	ClientConfig func(billing.PaymentProvider) map[string]any
}

// GetConfig answers the client's configuration (plan §7). Nothing here is
// secret: a publishable key is the credential a provider designs to reach a
// browser.
//
// The existing top-level fields keep their values and VOCABULARY — `receipt_mode`
// answers `stripe`, never `provider`, until the contract release — so an old web
// build's parser keeps passing. `default_provider` and the `providers` map are
// the additions the new client reads (MP-11).
func (a *BillingConfigAPI) GetConfig(c *gin.Context) {
	currency := a.Currency
	if currency == "" {
		currency = "USD"
	}
	providers := gin.H{}
	defaultProvider := ""
	if a.Providers != nil {
		defaultProvider = string(a.Providers.DefaultName())
		a.Providers.Each(func(p billing.PaymentProvider) {
			cfg := map[string]any{}
			if a.ClientConfig != nil {
				cfg = a.ClientConfig(p)
			}
			providers[string(p.Name())] = cfg
		})
	}
	// The legacy top-level fields describe the DEFAULT provider, because a legacy
	// client initialises Stripe.js from `publishable_key` and then confirms
	// whatever the service creates. With another provider as the default that
	// key would drive a form no created intent can be confirmed in, so it is
	// published only when Stripe IS the default; `providers.stripe` still carries
	// it for a client that picks its adapter by provider (MP-11).
	publishable := strings.TrimSpace(a.Config.PublishableKey)
	if defaultProvider != "" && defaultProvider != string(billing.ProviderStripe) {
		publishable = ""
	}
	c.JSON(http.StatusOK, gin.H{
		"card_entry":       string(a.Config.cardEntry()),
		"publishable_key":  publishable,
		"currency":         currency,
		"receipt_mode":     a.Config.receiptMode().WireValue(),
		"default_provider": defaultProvider,
		"providers":        providers,
	})
}

// SelfServeAPI is the saved-card and auto top-up surface (P2). Every route is
// scoped to the delegation token's subject; there is no org parameter (PB-5).
type SelfServeAPI struct {
	Service         *deposits.Service
	SubjectResolver *SubjectResolver
}

type setupIntentRequest struct {
	ClientOperationKey string `json:"client_operation_key"`
}

// PostSetupIntent is POST /v1/billing/payment-methods/setup-intents.
func (a *SelfServeAPI) PostSetupIntent(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	var req setupIntentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	key := strings.TrimSpace(req.ClientOperationKey)
	if key == "" {
		key = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	}
	email := ""
	if claims := claimsFrom(c); claims != nil {
		email = claims.TokamakPrincipalEmail
	}
	res, err := a.Service.CreateSetupIntent(c.Request.Context(), subjectID, key, email)
	if err != nil {
		writeError(c, err)
		return
	}
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
	}
	c.JSON(status, res)
}

// paymentMethodResponse is one saved card on the wire.
type paymentMethodResponse struct {
	PaymentMethodID string `json:"payment_method_id"`
	// Provider names the adapter the card lives at (MP-11); a purchase naming
	// this card is created there. ProviderPaymentMethodID is the chargeable
	// handle; `stripe_payment_method_id` is the same value under the key the
	// deployed client reads, kept until the contract release (plan §7) — and
	// populated for a STRIPE card only, so a legacy reader never takes another
	// provider's handle for a Stripe one.
	Provider                string    `json:"provider"`
	ProviderPaymentMethodID string    `json:"provider_payment_method_id"`
	StripePaymentMethodID   string    `json:"stripe_payment_method_id"`
	Brand                   string    `json:"brand"`
	Last4                   string    `json:"last4"`
	ExpMonth                int       `json:"exp_month"`
	ExpYear                 int       `json:"exp_year"`
	IsDefault               bool      `json:"is_default"`
	AttachedAt              time.Time `json:"attached_at"`
}

// stripeAliasFor is the deprecated `stripe_*` wire value: the handle when the
// object is Stripe's, empty otherwise.
func stripeAliasFor(provider billing.ProviderName, handle string) string {
	if provider == billing.ProviderStripe {
		return handle
	}
	return ""
}

func paymentMethodToDTO(p billing.PaymentMethod) paymentMethodResponse {
	return paymentMethodResponse{
		PaymentMethodID:         p.PaymentMethodID,
		Provider:                string(p.Provider),
		ProviderPaymentMethodID: p.ProviderPaymentMethodID,
		StripePaymentMethodID:   stripeAliasFor(p.Provider, p.ProviderPaymentMethodID),
		Brand:                   p.Brand,
		Last4:                   p.Last4,
		ExpMonth:                p.ExpMonth,
		ExpYear:                 p.ExpYear,
		IsDefault:               p.IsDefault,
		AttachedAt:              p.AttachedAt,
	}
}

// GetPaymentMethods is GET /v1/billing/payment-methods. It answers from the
// provider, reconciling the projection on the way.
func (a *SelfServeAPI) GetPaymentMethods(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	cards, err := a.Service.ListPaymentMethods(c.Request.Context(), subjectID)
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]paymentMethodResponse, 0, len(cards))
	for _, p := range cards {
		out = append(out, paymentMethodToDTO(p))
	}
	c.JSON(http.StatusOK, gin.H{"payment_methods": out})
}

// PutDefaultPaymentMethod is PUT /v1/billing/payment-methods/:paymentMethodId/default.
func (a *SelfServeAPI) PutDefaultPaymentMethod(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	pm, err := a.Service.SetDefaultPaymentMethod(c.Request.Context(), subjectID, c.Param("paymentMethodId"))
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, paymentMethodToDTO(pm))
}

// DeletePaymentMethod is DELETE /v1/billing/payment-methods/:paymentMethodId.
// 204 on success; 409 `conflict` for the only card of a wallet with auto top-up on.
func (a *SelfServeAPI) DeletePaymentMethod(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	if _, err := a.Service.DetachPaymentMethod(c.Request.Context(), subjectID, c.Param("paymentMethodId")); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// autoTopupResponse is the policy on the wire. Amounts are decimal strings.
type autoTopupResponse struct {
	Enabled              bool         `json:"enabled"`
	Threshold            string       `json:"threshold"`
	Amount               string       `json:"amount"`
	Failures             int          `json:"failures"`
	DisabledReason       string       `json:"disabled_reason"`
	LastAttemptAt        *time.Time   `json:"last_attempt_at"`
	LastDepositID        string       `json:"last_deposit_id"`
	DefaultPaymentMethod *cardSummary `json:"default_payment_method"`
}

func autoTopupToDTO(p billing.AutoTopupPolicy) autoTopupResponse {
	out := autoTopupResponse{
		Enabled:        p.Enabled,
		Threshold:      p.Threshold.String(),
		Amount:         p.Amount.String(),
		Failures:       p.Failures,
		DisabledReason: p.DisabledReason,
		LastAttemptAt:  p.LastAttemptAt,
		LastDepositID:  p.LastDepositID,
	}
	if p.DefaultCard != nil {
		out.DefaultPaymentMethod = &cardSummary{Brand: p.DefaultCard.Brand, Last4: p.DefaultCard.Last4}
	}
	return out
}

// GetAutoTopup is GET /v1/billing/auto-topup.
func (a *SelfServeAPI) GetAutoTopup(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	policy, err := a.Service.ReadAutoTopup(c.Request.Context(), subjectID)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, autoTopupToDTO(policy))
}

type autoTopupRequest struct {
	Enabled   bool   `json:"enabled"`
	Threshold string `json:"threshold"`
	Amount    string `json:"amount"`
}

// PutAutoTopup is PUT /v1/billing/auto-topup. Amounts are DECIMAL STRINGS; a
// JSON number is refused by the binder rather than rounded.
func (a *SelfServeAPI) PutAutoTopup(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	var req autoTopupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body: amounts are decimal strings"))
		return
	}
	policy, err := a.Service.SetAutoTopup(c.Request.Context(), deposits.SetAutoTopupRequest{
		SubjectID: subjectID, Enabled: req.Enabled, Threshold: req.Threshold, Amount: req.Amount,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, autoTopupToDTO(policy))
}

// mountSelfServeRoutes registers P2's customer-facing routes under the gateway
// group. The gateway's method-based policy gates GET on org.billing.view and
// everything else on org.billing.manage.
func mountSelfServeRoutes(group *gin.RouterGroup, dep *depositWiring) {
	group.GET("/deposits/:depositId/receipt", dep.api.GetReceipt)
	if dep.selfServ == nil {
		return
	}
	group.POST("/payment-methods/setup-intents", dep.selfServ.PostSetupIntent)
	group.GET("/payment-methods", dep.selfServ.GetPaymentMethods)
	group.PUT("/payment-methods/:paymentMethodId/default", dep.selfServ.PutDefaultPaymentMethod)
	group.DELETE("/payment-methods/:paymentMethodId", dep.selfServ.DeletePaymentMethod)
	group.GET("/auto-topup", dep.selfServ.GetAutoTopup)
	group.PUT("/auto-topup", dep.selfServ.PutAutoTopup)
}

// subjectKindsOf discovers the fee tier's reader on the store, or nil.
func subjectKindsOf(store billing.Store) billing.SubjectKindReader {
	if r, ok := store.(billing.SubjectKindReader); ok {
		return r
	}
	return nil
}
