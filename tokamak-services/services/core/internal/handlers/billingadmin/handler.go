// Package billingadmin is the admin console's door into billing's operator
// surface.
//
// Billing's /internal/v1/ops/* routes sit behind a cluster-private service
// token that the gateway cannot mint, so an administrator had no way to reach
// them from a browser. This handler is mounted under /v1/admin/billing/ops
// (RequireAdmin, rate limited, platform scope) and relays each call to billing
// with core's own ops token, adding the one thing billing cannot know: WHO the
// human was.
//
// Billing audits the actor of every mutating verb as the verified service
// principal — a token fingerprint — and offers exactly one slot for a human
// name, `on_behalf_of`. This handler fills that slot from the verified admin
// principal on every mutating relay and refuses to let the request body set it,
// so the audit trail names the administrator who clicked rather than whatever
// a client typed. `reason` stays the operator's to write, and a mutating call
// without one is refused here, before it reaches billing.
package billingadmin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	billingclient "tokamak/core/internal/infra/billing"
	middleware "tokamak/core/internal/middleware"
)

// Handler relays admin calls to billing's operator surface.
type Handler struct {
	client *billingclient.OpsClient
	log    zerolog.Logger
}

func NewHandler(client *billingclient.OpsClient, log zerolog.Logger) *Handler {
	return &Handler{client: client, log: log.With().Str("component", "billing-admin").Logger()}
}

// maxMutationBody bounds an operator's request body. A reason and a few
// fields; nothing an operator types is a megabyte.
const maxMutationBody = 64 << 10

// Reads: query string forwarded, body ignored.

func (h *Handler) Report(c *gin.Context)       { h.relayGet(c, "/report") }
func (h *Handler) Wallets(c *gin.Context)      { h.relayGet(c, "/wallets") }
func (h *Handler) FeeSchedules(c *gin.Context) { h.relayGet(c, "/fee-schedules") }
func (h *Handler) Deposits(c *gin.Context)     { h.relayGet(c, "/deposits") }
func (h *Handler) Inbox(c *gin.Context)        { h.relayGet(c, "/inbox") }
func (h *Handler) RefundOrders(c *gin.Context) { h.relayGet(c, "/refund-orders") }
func (h *Handler) Disputes(c *gin.Context)     { h.relayGet(c, "/disputes") }

func (h *Handler) Wallet(c *gin.Context) {
	h.relayGet(c, "/wallets/"+url.PathEscape(c.Param("subject")))
}

func (h *Handler) FreezeHolds(c *gin.Context) {
	h.relayGet(c, "/wallets/"+url.PathEscape(c.Param("subject"))+"/freeze-holds")
}

// Mutations: body forwarded with on_behalf_of set from the verified admin.

func (h *Handler) DepositClose(c *gin.Context) {
	h.relayMutation(c, "/deposits/"+url.PathEscape(c.Param("id"))+"/close")
}

func (h *Handler) DepositReconcile(c *gin.Context) {
	h.relayMutation(c, "/deposits/"+url.PathEscape(c.Param("id"))+"/reconcile")
}

func (h *Handler) DepositRefund(c *gin.Context) {
	h.relayMutation(c, "/deposits/"+url.PathEscape(c.Param("id"))+"/refund")
}

func (h *Handler) InboxReplay(c *gin.Context) {
	h.relayMutation(c, "/inbox/"+url.PathEscape(c.Param("id"))+"/replay")
}

func (h *Handler) WalletActivation(c *gin.Context) {
	h.relayMutation(c, "/wallets/"+url.PathEscape(c.Param("subject"))+"/activation")
}

func (h *Handler) FreezeOverride(c *gin.Context) {
	h.relayMutation(c, "/wallets/"+url.PathEscape(c.Param("subject"))+"/freeze-override")
}

func (h *Handler) DisputeClose(c *gin.Context) {
	h.relayMutation(c, "/disputes/"+url.PathEscape(c.Param("id"))+"/close")
}

func (h *Handler) relayGet(c *gin.Context, path string) {
	h.relay(c, http.MethodGet, path, c.Request.URL.Query(), nil)
}

func (h *Handler) relayMutation(c *gin.Context, path string) {
	forward, status := shapeMutationBody(c, h)
	if status != 0 {
		return
	}
	h.relay(c, http.MethodPost, path, nil, forward)
}

// shapeMutationBody reads, validates and stamps an operator's body. It writes
// the refusal itself and returns its status; 0 means the body may be relayed.
func shapeMutationBody(c *gin.Context, h *Handler) ([]byte, int) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxMutationBody+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "could not read request body"})
		return nil, http.StatusBadRequest
	}
	if len(raw) > maxMutationBody {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large"})
		return nil, http.StatusRequestEntityTooLarge
	}
	// Fields are kept as the BYTES the operator sent. This is a money surface:
	// decoding into map[string]any would re-encode every number through float64
	// (5.00 → 5, an id above 2^53 silently rounded), and the relay can never
	// know it altered a value. Only the two fields the relay owns are touched.
	body := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "request body must be a JSON object"})
			return nil, http.StatusBadRequest
		}
	}
	var reason string
	if r, ok := body["reason"]; ok {
		_ = json.Unmarshal(r, &reason)
	}
	if strings.TrimSpace(reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason is required: billing records why every operator action was taken"})
		return nil, http.StatusBadRequest
	}
	operator := operatorOf(c)
	if operator == "" {
		// RequireAdmin already ran, so this is a wiring fault, not an anonymous
		// caller — but a mutating relay with no human to name must not proceed.
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not identify the administrator"})
		return nil, http.StatusInternalServerError
	}
	// The body's own on_behalf_of, if any, is overwritten: the audit slot names
	// the verified administrator, never what a client typed.
	onBehalf, _ := json.Marshal(operator)
	body["on_behalf_of"] = json.RawMessage(onBehalf)
	forward, err := json.Marshal(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "could not encode request body"})
		return nil, http.StatusBadRequest
	}
	return forward, 0
}

func (h *Handler) relay(c *gin.Context, method, path string, query url.Values, body []byte) {
	if h == nil || h.client == nil || !h.client.Configured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "billing operator surface not configured",
			"hint":  "set TOKAMAK_BILLING_URL and TOKAMAK_BILLING_OPS_TOKEN on core; the token must be one of billing's TOKAMAK_BILLING_OPS_TOKENS",
		})
		return
	}
	resp, err := h.client.Do(c.Request.Context(), method, path, query, body)
	if err != nil {
		if errors.Is(err, billingclient.ErrOpsNotConfigured) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "billing operator surface not configured"})
			return
		}
		h.log.Error().Err(err).Str("method", method).Str("path", path).Msg("[billing-admin] relay failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": "billing operator surface unreachable"})
		return
	}
	// Reads are logged with the operator too: the book, a wallet, an open
	// dispute are customer money facts, and who looked is part of the record.
	verb := "operator read relayed"
	if method != http.MethodGet {
		verb = "operator action relayed"
	}
	h.log.Info().Str("method", method).Str("path", path).Int("status", resp.Status).Str("operator", operatorOf(c)).Msg("[billing-admin] " + verb)
	ct := resp.ContentType
	if ct == "" {
		ct = "application/json"
	}
	c.Data(resp.Status, ct, resp.Body)
}

// operatorOf names the verified administrator. It reads the gateway's verified
// principal first — the same source billingops.actorOf uses, so the two audit
// trails name the same actor — and falls back to core's own auth principal for
// a directly-authenticated caller. It never reads the request body.
func operatorOf(c *gin.Context) string {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		if email := strings.TrimSpace(ar.Principal.Email); email != "" {
			return email
		}
		if ar.Principal.ID != 0 {
			return string(ar.Principal.Type) + ":" + strconv.FormatInt(ar.Principal.ID, 10)
		}
	}
	principal, ok := middleware.PrincipalFromContext(c)
	if !ok {
		return ""
	}
	for _, v := range []string{principal.Email, principal.Username, principal.ID} {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
