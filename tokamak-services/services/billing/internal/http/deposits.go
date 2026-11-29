package httpapi

import (
	"crypto/subtle"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// DepositAPI is the gateway-facing deposit surface plus the two callback legs.
type DepositAPI struct {
	Service         *deposits.Service
	Store           billing.DepositStore
	SubjectResolver *SubjectResolver
	Now             func() time.Time
	// ReceiptMode says which receipt links the customer-facing DTOs publish (P2).
	// Empty reads as `both`.
	ReceiptMode billing.ReceiptMode
	// Providers answers whether a deposit's provider has a receipt URL (MP-13),
	// so MP-14 can publish the Tokamak receipt when it does not.
	Providers *billing.ProviderRegistry
}

// providerHasReceipt is the deposit's provider's receipt capability. An
// unconfigured provider (a row this deployment cannot route) is read as having
// none, so the Tokamak receipt is published for it.
func (a *DepositAPI) providerHasReceipt(d billing.Deposit) bool {
	if a.Providers == nil {
		return false
	}
	p, err := a.Providers.Get(d.Provider)
	if err != nil {
		return false
	}
	return p.Capabilities().ProviderReceiptURL
}

// createDepositRequest is the wire shape of POST /v1/billing/deposits.
//
// The amount is a DECIMAL STRING, never a JSON number, for the reason the DTO
// file states: a JSON number is an IEEE-754 double in every mainstream parser,
// and a purchase amount that survives the encoder and not the decoder is a
// customer charged something they did not type.
//
// There are deliberately no `success_url` / `cancel_url` fields. Billing owns
// both (see deposits.Config.ReturnBaseURL): a client-supplied return URL on a
// route that mints a capability is an open redirect that leaks the capability
// through the Referer of whatever page the attacker names.
type createDepositRequest struct {
	// ClientOperationKey is REQUIRED. Without it a retried request is
	// indistinguishable from a second purchase.
	ClientOperationKey string `json:"client_operation_key"`
	ReviewedQuoteID    string `json:"reviewed_quote_id"`
	Amount             string `json:"amount"`
	Currency           string `json:"currency"`
	// Mode is `elements` or `checkout`; empty takes the deployment default (P2).
	Mode string `json:"mode"`
	// PaymentMethodID is a saved card's provider id (elements only).
	PaymentMethodID string `json:"payment_method_id"`
	// SavePaymentMethod keeps the card the customer enters, for auto top-up.
	SavePaymentMethod bool `json:"save_payment_method"`
}

// PostDeposit is POST /v1/billing/deposits.
//
// Gateway-gated on `org.billing.manage` (the catch-all entry in
// gatewayRoutePolicies covers every non-GET verb under /v1/billing), and the
// payer is resolved from the delegation token's subject claim — never from the
// body. PB-5 rejects request-time org selection outright: a caller-selectable
// payer is spoofable and is not a security boundary.
func (a *DepositAPI) PostDeposit(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	var req createDepositRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	// The idempotency key may also arrive as a header, which is what most HTTP
	// clients and every Stripe-shaped SDK expect. The body wins when both are
	// present and disagree only in the sense that the body is checked first —
	// there is no merging, because a request naming two different keys has no
	// single intent.
	key := strings.TrimSpace(req.ClientOperationKey)
	if key == "" {
		key = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	}

	// The principal's email, from the VERIFIED claims, so the Stripe customer
	// created for this wallet receives Stripe's own receipts. It is read from the
	// claims the middleware verified, never from the body.
	email := ""
	if claims := claimsFrom(c); claims != nil {
		email = claims.TokamakPrincipalEmail
	}
	res, err := a.Service.Create(c.Request.Context(), deposits.CreateRequest{
		SubjectID:         subjectID,
		ClientOpKey:       key,
		ReviewedQuoteID:   strings.TrimSpace(req.ReviewedQuoteID),
		Amount:            req.Amount,
		Currency:          req.Currency,
		Mode:              req.Mode,
		PaymentMethodID:   strings.TrimSpace(req.PaymentMethodID),
		SavePaymentMethod: req.SavePaymentMethod,
		PrincipalEmail:    email,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	status := http.StatusCreated
	if res.Replayed {
		// A replay is 200, not 201: nothing was created. The distinction is what
		// lets a client tell "my retry was absorbed" from "I just started a second
		// purchase", which is the whole reason the key is mandatory.
		status = http.StatusOK
	}
	c.JSON(status, res)
}

// GetDeposit is GET /v1/billing/deposits/:depositId — the support-grade read.
//
// It is scoped to the caller's own subject. A deposit id is a UUID and therefore
// unguessable, but "unguessable" is not an authorization model: a leaked id from
// a log or a screenshot must not read another org's purchase.
func (a *DepositAPI) GetDeposit(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	dep, err := a.Store.ReadDeposit(c.Request.Context(), c.Param("depositId"))
	if err != nil {
		writeError(c, err)
		return
	}
	if dep.SubjectID != subjectID {
		// The SAME answer a missing deposit gets. Distinguishing them would build
		// a cross-org existence oracle out of a 403.
		writeError(c, billing.ErrDepositNotFound(c.Param("depositId")))
		return
	}
	c.JSON(http.StatusOK, depositToDTOWith(dep, a.receiptMode(), a.providerHasReceipt(dep)))
}

func (a *DepositAPI) receiptMode() billing.ReceiptMode {
	if a.ReceiptMode == "" {
		return billing.ReceiptModeBoth
	}
	return a.ReceiptMode
}

// GetDeposits is GET /v1/billing/deposits — the caller-facing purchase history.
//
// It exists because without it there ISN'T one. Until D2 the billing service
// published a create and a by-id read, and listing lived only on the operator
// surface behind its own service token — so the web UI rendered the purchases
// THAT BROWSER had started, out of a local record, and said so on the screen.
// A history that is per-device is not a history: a purchase made on a phone, by
// a colleague, or before a cache clear was simply absent, and absent is exactly
// what a customer looking for a missing payment reads as "you never took my
// money".
//
// Scoping is the resolved subject and nothing else. There is no org parameter to
// pass, correct or otherwise (PB-5), and the store takes the subject as its own
// required field rather than as one filter among many.
//
// Pagination is a KEYSET, exposed as an opaque-ish (before, before_id) pair
// echoed back as `next`. An offset over a table a customer is adding rows to
// repeats and skips purchases, and "page 2 is missing a payment" is
// indistinguishable from the failure this endpoint was added to rule out.
func (a *DepositAPI) GetDeposits(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}

	q := billing.DepositHistoryQuery{SubjectID: subjectID}
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		n, cerr := strconv.Atoi(raw)
		if cerr != nil || n <= 0 {
			writeError(c, billing.ErrInvalidRequest("limit must be a positive integer"))
			return
		}
		q.Limit = n
	}
	// Both halves of the cursor or neither. Half a keyset silently means "start
	// again from the newest", which is the repeat this pagination shape exists to
	// avoid — so it is refused rather than interpreted.
	before, beforeID := strings.TrimSpace(c.Query("before")), strings.TrimSpace(c.Query("before_id"))
	if (before == "") != (beforeID == "") {
		writeError(c, billing.ErrInvalidRequest(
			"before and before_id are one cursor and must be given together"))
		return
	}
	if before != "" {
		at, perr := time.Parse(time.RFC3339Nano, before)
		if perr != nil {
			writeError(c, billing.ErrInvalidRequest("before must be an RFC3339 timestamp"))
			return
		}
		q.Before, q.BeforeID = at, beforeID
	}

	found, err := a.Store.ListDepositsBySubject(c.Request.Context(), q)
	if err != nil {
		writeError(c, err)
		return
	}

	out := make([]depositResponse, 0, len(found))
	for _, d := range found {
		out = append(out, depositToDTOWith(d, a.receiptMode(), a.providerHasReceipt(d)))
	}
	body := gin.H{"deposits": out, "page_size": q.PageSize()}
	// The cursor is published only when the page was FULL. A short page is the
	// end of the history, and handing back a cursor there would have a client
	// make one more request to learn what this response already knew.
	if len(found) == q.PageSize() {
		last := found[len(found)-1]
		body["next"] = gin.H{
			"before":    last.CreatedAt.UTC().Format(time.RFC3339Nano),
			"before_id": last.DepositID,
		}
	}
	c.JSON(http.StatusOK, body)
}

// GetSuccessCallback is GET /v1/billing/deposits/:depositId/callback/success.
//
// OUTSIDE the identity group: Stripe returns the customer's browser here as a
// top-level navigation, so there is no Authorization header and no delegation
// JWT to have. The credential is a capability instead, and TWO are accepted:
//
//   - `session_id`, which Stripe substitutes into the success URL. It is
//     provider-issued, ~60 characters of entropy, and bound to this deposit
//     through the UNIQUE `stripe_checkout_session_id` column.
//   - `token`, the service-issued capability returned exactly once from the
//     create call, for a client running its own redirect flow.
//
// Two are accepted because the Stripe idempotency key is bound to the request
// body: a random token embedded in `success_url` would make every re-drive of a
// crashed create fail with an idempotency error. See deposits.Service.successURL.
//
// The handler does a synchronous reconcile so a customer who just paid sees the
// credited balance immediately rather than after the next webhook. That is a
// LATENCY optimisation and nothing more — the webhook and the sweep are what
// guarantee the credit, and a failure here is not surfaced as a payment failure.
func (a *DepositAPI) GetSuccessCallback(c *gin.Context) {
	depositID := c.Param("depositId")
	dep, err := a.Store.ReadDeposit(c.Request.Context(), depositID)
	if err != nil {
		// Deliberately the generic capability refusal rather than the store's
		// 404: an unauthenticated route must not tell a caller whether a deposit
		// id exists.
		writeError(c, invalidCapability())
		return
	}
	if !a.authorizeCallback(c, dep) {
		writeError(c, invalidCapability())
		return
	}

	// Best-effort. A provider hiccup here must not look like a failed payment to
	// the customer, so the error is logged and the current state is returned.
	//
	// The predicate is NeedsReconcile rather than Nonterminal: a deposit an
	// out-of-order failure event already marked FAILED can still have settled,
	// and this handler — reached by the browser Stripe redirects after a
	// successful payment — is the one place that holds both the deposit and a
	// live provider connection at exactly the moment the customer is looking.
	if a.Service.NeedsReconcile(dep) {
		if updated, rerr := a.Service.Reconcile(c.Request.Context(), dep); rerr != nil {
			log.Warn().Err(rerr).Str("deposit_id", depositID).
				Msg("checkout callback could not reconcile the deposit; the webhook and the sweep still will")
		} else {
			dep = updated
		}
	}

	if target := a.Service.AppReturnURL(); target != "" {
		c.Redirect(http.StatusSeeOther, appendDepositQuery(target, dep))
		return
	}
	// The NARROW view. This route's credential is a capability, not an identity,
	// so it must not publish the organisation's financial state — see
	// checkoutOutcomeResponse.
	c.JSON(http.StatusOK, checkoutOutcomeToDTO(dep))
}

// GetCancelCallback is GET /v1/billing/deposits/:depositId/callback/cancel.
//
// It reads no deposit state and requires no credential, because it has nothing
// to do. A customer who clicks "back" has NOT cancelled the payment: the session
// is still open and still payable until it expires, so recording CANCELLED here
// would assert a status the provider disagrees with — and one the monotone rule
// would then have to be argued out of when the customer returns and pays.
//
// The authoritative cancellation is `checkout.session.expired`, confirmed by the
// sweep. This route exists only so Stripe has somewhere to send the browser, and
// answering without touching state is what keeps it safe to leave
// unauthenticated.
func (a *DepositAPI) GetCancelCallback(c *gin.Context) {
	if target := a.Service.AppReturnURL(); target != "" {
		c.Redirect(http.StatusSeeOther, appendQuery(target, "checkout=cancelled"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"checkout": "cancelled"})
}

// authorizeCallback verifies whichever capability arrived.
//
// Both comparisons are constant-time. The session-id comparison matters as much
// as the token's: it is a secret bound to this deposit, and a byte-at-a-time
// timing signal over it would let an attacker who knows a deposit id recover the
// session id one character at a time.
func (a *DepositAPI) authorizeCallback(c *gin.Context, dep billing.Deposit) bool {
	now := a.now()
	if token := strings.TrimSpace(c.Query("token")); token != "" {
		return billing.VerifyCapabilityToken(
			dep.CallbackTokenHash, dep.CallbackTokenExpiresAt, token, now) == nil
	}
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if sessionID == "" || dep.ProviderSessionID == "" {
		return false
	}
	// The provider-issued capability shares the service-issued one's expiry, so
	// there is one time bound rather than two that can drift.
	if exp := dep.CallbackTokenExpiresAt; exp == nil || now.After(*exp) {
		return false
	}
	return subtle.ConstantTimeCompare(
		[]byte(sessionID), []byte(dep.ProviderSessionID)) == 1
}

func (a *DepositAPI) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now().UTC()
}

func invalidCapability() error {
	return &billing.ProtocolError{
		Code: billing.CodeInvalidCapability, Status: http.StatusNotFound,
		Message: "this checkout link is not valid", NoStore: true,
	}
}

// appendDepositQuery adds the outcome to the app return URL without assuming
// whether it already carries a query string. The values are escaped: a deposit
// id is a UUID and the display status a closed enum today, but the redirect is
// the one place a future value containing `&` or `#` would inject a parameter
// or truncate the URL, and escaping costs nothing.
func appendDepositQuery(target string, dep billing.Deposit) string {
	return appendQuery(target,
		"deposit="+url.QueryEscape(dep.DepositID)+"&status="+url.QueryEscape(dep.DisplayStatus()))
}

// appendQuery joins an already-encoded query fragment onto target with `?` or
// `&` depending on whether target carries a query string. Both callbacks use
// it, so the cancel leg can no longer produce a second `?` — which silently
// dropped `checkout=cancelled` behind an app URL that had its own parameters.
func appendQuery(target, query string) string {
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	return target + sep + query
}
