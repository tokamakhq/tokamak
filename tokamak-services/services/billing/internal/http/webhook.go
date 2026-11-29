package httpapi

import (
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// MaxWebhookBody bounds a webhook request body at 1 MiB, for every provider.
// The signature is computed over the RAW bytes, so the body must be read whole
// before anything can be trusted, and an unbounded read on an unauthenticated
// route is a memory-exhaustion primitive.
const MaxWebhookBody = 1 << 20

// WebhookAPI is POST /v1/billing/webhooks/<provider>, one instance per
// configured adapter with a webhook secret.
//
// It lives OUTSIDE the identity group (plan §4.1) because a payment provider has
// no Tokamak credential and never will. The authenticator is the adapter's
// signature check ([billing.PaymentProvider.VerifyWebhook]), and everything
// below depends on doing things in the right order.
type WebhookAPI struct {
	Service *deposits.Service
	// Provider is the adapter that verifies this route's envelopes. The route is
	// NOT MOUNTED for an adapter without a signing secret (presence gates
	// mounting, MP-12), so VerifyWebhook never sees an unsigned deployment — but
	// every adapter asserts the secret anyway, because "verify with an empty
	// secret" is one refactor away from accepting anything.
	Provider billing.PaymentProvider
}

// Path is the route this instance answers on.
func (a *WebhookAPI) Path() string {
	return "/v1/billing/webhooks/" + string(a.Provider.Name())
}

// PostWebhook ingests one provider event.
//
// The order is the security property, and each step is placed where it is for a
// stated reason:
//
//  1. read the RAW body, bounded. The signature is computed over the exact
//     bytes, so any decode-then-re-encode invalidates it; the bound exists
//     because an unbounded read on an unauthenticated route is a
//     memory-exhaustion primitive.
//  2. VERIFY THE SIGNATURE, in the adapter. Nothing before this point may
//     branch on the payload's content.
//  3. check the livemode/band. AFTER the signature, so an unsigned caller
//     cannot probe which band this deployment is in by watching which payloads
//     get a different status. An adapter whose provider carries no livemode on
//     events asserts its configured band on the event (MP-8), so the check is
//     satisfied by construction there and catches a dashboard misconfiguration
//     where the provider does carry one.
//  4. store in the inbox and answer 200.
//
// The EFFECT is not applied here. Storing first and draining after makes the
// retry ours, with our own backoff, and keeps a slow ledger write from becoming
// a webhook timeout and a redelivery storm. The consequence is that a 200 no
// longer means "credited"; the age-based alert and the ops surface exist for
// exactly that.
func (a *WebhookAPI) PostWebhook(c *gin.Context) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, MaxWebhookBody))
	if err != nil {
		log.Warn().Err(err).Msg("[billing/webhook] could not read the request body")
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "webhook.unreadable"}})
		return
	}
	if len(raw) == int(MaxWebhookBody) {
		// A body that exactly fills the limit was probably TRUNCATED, and a
		// truncated body cannot verify anyway. Refusing explicitly means the log
		// says "too large" rather than "invalid signature", which is the
		// difference between an operator raising the limit and an operator
		// hunting for a key mismatch.
		log.Warn().Int("limit", MaxWebhookBody).Msg("[billing/webhook] body exceeded the limit")
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{"code": "webhook.too_large"}})
		return
	}

	receivedAt := time.Now().UTC()
	if a.Service != nil {
		receivedAt = a.Service.Now()
	}
	ev, err := a.Provider.VerifyWebhook(billing.WebhookEnvelope{
		Headers:    c.Request.Header,
		Body:       raw,
		ReceivedAt: receivedAt,
	})
	if err != nil {
		// Terse on purpose: the verification failure reason is never echoed, so a
		// prober learns nothing about the secret or the tolerance window. An
		// adapter's band refusal on the payload's own metadata (plan §5.3) lands
		// here too, as the same 400.
		log.Warn().Err(err).Str("provider", string(a.Provider.Name())).
			Msg("[billing/webhook] signature verification failed")
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeVerificationFailed {
			// Signed, and refused by the adapter on its OWN band check (a typed
			// verification failure): the same answer as the route's check below.
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "webhook.livemode_mismatch"}})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "webhook.invalid_signature"}})
		return
	}

	if ev.Livemode != a.Provider.Livemode() {
		// 400, NOT a 5xx: this event will never be applicable to this deployment,
		// so a 5xx would make the provider retry it for days. A 400 is the
		// provider's signal to stop.
		log.Error().
			Str("provider", string(a.Provider.Name())).
			Str("event_id", ev.ID).
			Str("type", ev.Type).
			Bool("event_livemode", ev.Livemode).
			Bool("adapter_livemode", a.Provider.Livemode()).
			Msg("[billing/webhook] livemode does not match the deployment band")
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "webhook.livemode_mismatch"}})
		return
	}

	fresh, err := a.Service.Ingest(c.Request.Context(), ev)
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeVerificationFailed {
			// The service's own band guard, same disposition as above.
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "webhook.livemode_mismatch"}})
			return
		}
		// 5xx so the provider retries. This is the ONE failure that genuinely wants
		// provider-side retry: we could not durably record the event, so we have
		// no other copy of it.
		log.Error().Err(err).Str("event_id", ev.ID).Msg("[billing/webhook] could not store the event")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "webhook.store_failed"}})
		return
	}
	// A duplicate gets the SAME 200 as a new event. Anything else invites a
	// retry of an event we already hold.
	c.JSON(http.StatusOK, gin.H{"received": true, "stored": fresh})
}
