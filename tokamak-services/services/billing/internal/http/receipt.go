package httpapi

import (
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// The Tokamak receipt (P2): GET /v1/billing/deposits/:depositId/receipt.
//
// Self-contained HTML with no external assets — a receipt that loads a script or
// a stylesheet from somewhere is a receipt whose contents somebody else can
// change — and the SAME fields as JSON for a client that says so with Accept.
//
// It is scoped to the caller's own subject like every other deposit read (a
// foreign deposit is the same 404 as a missing one), and it exists only for a
// SUCCEEDED deposit: a receipt for an unsettled payment is a receipt for nothing,
// so anything else is a 409.

// receiptView is the receipt's data, rendered to HTML or to JSON.
type receiptView struct {
	DepositID       string     `json:"deposit_id"`
	Seller          string     `json:"seller"`
	SubjectID       string     `json:"billing_subject_id"`
	Date            *time.Time `json:"date"`
	Currency        string     `json:"currency"`
	Principal       string     `json:"principal"`
	Fee             string     `json:"fee"`
	Tax             string     `json:"tax"`
	Gross           string     `json:"gross"`
	Credited        string     `json:"credited"`
	CardBrand       string     `json:"card_brand"`
	CardLast4       string     `json:"card_last4"`
	PaymentIntentID string     `json:"payment_intent_id"`
	ChargeID        string     `json:"charge_id"`
	DepositKind     string     `json:"deposit_kind"`
	StripeReceipt   string     `json:"receipt_url,omitempty"`
}

// GetReceipt renders the receipt.
func (a *DepositAPI) GetReceipt(c *gin.Context) {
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
		writeError(c, billing.ErrDepositNotFound(c.Param("depositId")))
		return
	}
	if dep.PaymentStatus != billing.PaymentSucceeded || dep.CreditedPrincipal.IsZero() {
		writeError(c, billing.ErrSelfServeConflict(
			"deposit "+dep.DepositID+" is "+dep.DisplayStatus()+"; a receipt exists only for a settled purchase"))
		return
	}
	view := receiptOf(dep)
	if wantsJSON(c.GetHeader("Accept")) {
		c.JSON(http.StatusOK, view)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Status(http.StatusOK)
	if err := receiptTemplate.Execute(c.Writer, view); err != nil {
		// Headers are gone; the best that can be done is to log. The client sees a
		// truncated page rather than a JSON envelope inside an HTML document, so
		// the log line is the ONLY record that a receipt went out incomplete — a
		// discarded error here would make a broken template invisible until a
		// customer forwarded the half-page.
		log.Error().Err(err).Str("deposit_id", dep.DepositID).Str("billing_subject_id", subjectID).
			Msg("receipt template render failed after the headers were sent; the client received a truncated page")
	}
}

// wantsJSON is deliberately narrow: only an explicit application/json wins, so
// a browser's `text/html,*/*` gets the page.
func wantsJSON(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		if mt := strings.TrimSpace(strings.SplitN(part, ";", 2)[0]); mt == "application/json" {
			return true
		}
	}
	return false
}

func receiptOf(d billing.Deposit) receiptView {
	scale := d.Quote.MinorUnitScale
	if scale <= 0 {
		scale = 2
	}
	render := func(minor int64) string {
		a, err := money.FromMinor(minor, scale)
		if err != nil {
			return "invalid"
		}
		return trimScale(a.String(), scale)
	}
	return receiptView{
		DepositID:       d.DepositID,
		Seller:          "Tokamak",
		SubjectID:       d.SubjectID,
		Date:            d.CreditedAt,
		Currency:        d.Quote.Currency,
		Principal:       render(d.Quote.PrincipalMinor),
		Fee:             render(d.Quote.FeeMinor),
		Tax:             render(d.Quote.TaxMinor),
		Gross:           render(d.Quote.GrossMinor),
		Credited:        trimScale(d.CreditedPrincipal.String(), scale),
		CardBrand:       d.CardBrand,
		CardLast4:       d.CardLast4,
		PaymentIntentID: d.ProviderPaymentID,
		ChargeID:        d.ProviderChargeID,
		DepositKind:     string(d.Kind),
		StripeReceipt:   d.ProviderReceiptURL,
	}
}

// trimScale renders a 12-fraction-digit money string at the currency's scale.
// Display only; nothing computes with the result.
func trimScale(s string, scale int) string {
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return s
	}
	if scale == 0 {
		return s[:dot]
	}
	if len(s) > dot+1+scale {
		return s[:dot+1+scale]
	}
	return s
}

// receiptTemplate is inline CSS only: no fonts, no scripts, no images.
var receiptTemplate = template.Must(template.New("receipt").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Receipt {{.DepositID}}</title>
<style>
body{font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;margin:0;padding:32px;color:#111;background:#fff}
main{max-width:640px;margin:0 auto}
h1{font-size:20px;margin:0 0 4px}
.muted{color:#555;font-size:13px}
table{width:100%;border-collapse:collapse;margin-top:24px}
td{padding:8px 0;border-bottom:1px solid #eee;font-size:14px}
td.r{text-align:right;font-variant-numeric:tabular-nums}
tr.total td{font-weight:600;border-bottom:2px solid #111}
dl{display:grid;grid-template-columns:max-content 1fr;gap:6px 16px;margin-top:24px;font-size:13px}
dt{color:#555}dd{margin:0;word-break:break-all}
</style></head><body><main>
<h1>Receipt from {{.Seller}}</h1>
<div class="muted">Purchase {{.DepositID}}{{if .Date}} · {{.Date.UTC.Format "2006-01-02 15:04 UTC"}}{{end}}</div>
<table>
<tr><td>API credit</td><td class="r">{{.Principal}} {{.Currency}}</td></tr>
<tr><td>Card processing fee</td><td class="r">{{.Fee}} {{.Currency}}</td></tr>
<tr><td>Tax</td><td class="r">{{.Tax}} {{.Currency}}</td></tr>
<tr class="total"><td>Total charged</td><td class="r">{{.Gross}} {{.Currency}}</td></tr>
<tr><td>Credited to your balance</td><td class="r">{{.Credited}} {{.Currency}}</td></tr>
</table>
<dl>
<dt>Paid with</dt><dd>{{if .CardBrand}}{{.CardBrand}} ···· {{.CardLast4}}{{else}}card{{end}}</dd>
<dt>Account</dt><dd>{{.SubjectID}}</dd>
{{if .PaymentIntentID}}<dt>Payment</dt><dd>{{.PaymentIntentID}}</dd>{{end}}
{{if .ChargeID}}<dt>Charge</dt><dd>{{.ChargeID}}</dd>{{end}}
<dt>Seller</dt><dd>{{.Seller}}</dd>
</dl>
</main></body></html>
`))
