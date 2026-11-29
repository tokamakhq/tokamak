package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
)

// OpsAPI is the in-PR ops surface plan §5 row B3 requires ("dashboards + replay
// tooling in-PR").
//
// JSON only, no UI (D1 owns the web surface), and behind its OWN service token —
// a third credential, separate from the core-facing money API's and from core's
// future one. The reason is the same one servicetoken.go gives for the first
// split: a shared token has no revocation story, so rotating it for one caller
// breaks the other and in practice nobody rotates it. It also matters more here
// than usual, because these three verbs are the ones an operator uses at 3am and
// the ones an attacker would most like: list what is broken, re-trigger an
// effect, and declare a payment closed.
//
// Every mutating verb writes an audit row naming an ACTOR and a REASON. The
// reason is REQUIRED FROM THE CALLER — a manual close with no reason is a
// financial decision nobody signed — and the actor is taken from the VERIFIED
// PRINCIPAL rather than the body (opsActor), because an audit column filled in
// by the caller records what they chose to claim rather than who acted. A body
// may still name a human, as `on_behalf_of`, and that name is stored in its own
// column beside the actor, logged and echoed — but
// never stored AS the actor.
type OpsAPI struct {
	Store billing.DepositStore
	// Disputes is B4a's read/write surface for the dispute queue. Nil leaves the
	// dispute routes unmounted, on the same presence-gates-mounting rule the rest
	// of the service follows.
	Disputes billing.DisputeStore
	// Reconciler runs the operator's authoritative re-read. It is an interface
	// rather than the concrete service so this file keeps knowing nothing about
	// the provider bridge.
	Reconciler DepositReconciler
	// DisputeCloser is the audited manual dispute-close verb. Like the reconciler
	// it is an interface, so this file never learns what a Stripe dispute is.
	DisputeCloser DisputeCloser
	// Refunder and RefundReader are B4b's write and read halves of the refund
	// surface, split so the queue view cannot reach the saga. Nil leaves the verb
	// answering "not wired", on the presence rule the rest of the file follows.
	Refunder     DepositRefunder
	RefundReader RefundOrderReader
	// Activation is P2's audited activation write. Nil leaves the verb unmounted.
	Activation billing.ActivationStore
	// Customers is the parked-customer bind verb (plan §5.5). Nil leaves it unmounted.
	Customers ProviderCustomerBinder
	// Report is the operator READ surface (opsreport.go): the book at a
	// glance, the wallet listing, one wallet in full, the fee schedules. Nil
	// leaves those routes unmounted.
	Report billing.OpsReportStore
	Now    func() time.Time
}

// DisputeCloser records a provider-side terminal dispute verdict the webhook
// missed.
//
// It RE-READS the provider first and refuses unless the provider itself reports a
// terminal state — a local close would release the wallet's freeze and, on a won
// verdict, compensate a reversal whose money is still with the cardholder's bank.
type DisputeCloser interface {
	// `disputeKey` is the QUALIFIED key the listing shows (MP-3).
	CloseDisputeManually(ctx context.Context, disputeKey, actor, reason string) (billing.SettleDisputeResult, error)
}

// DepositReconciler is the operator re-read the ops surface exposes.
//
// It is the recovery path for the two states the machine deliberately will not
// resolve on its own: a deposit PARKED because no safe automatic action remained,
// and a payment that settled after its grace window closed. Neither is reachable
// by waiting, and neither is a manual close — closing records that a human
// stopped asking, credits nothing, and turns a recoverable payment into an
// abandoned one with paperwork.
//
// It cannot create a payable session; it only asks about the payment the deposit
// already has.
type DepositReconciler interface {
	// ReconcileNow re-reads the provider. `candidateSession` is the id an
	// operator found during review, for a deposit that has none recorded — the
	// only state from which a re-read has nothing to look at. It is verified
	// before it is used and empty is the normal case.
	ReconcileNow(ctx context.Context, depositID string, candidate billing.ReconcileCandidate) (billing.Deposit, error)
}

// ProviderCustomerBinder is the operator's answer to a PARKED customer binding
// (plan §5.5): the service verifies the id through the adapter before the store
// binds it. Nil leaves the verb unmounted.
type ProviderCustomerBinder interface {
	BindParkedCustomer(ctx context.Context, cmd billing.BindProviderCustomerCommand) error
}

func (o *OpsAPI) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now().UTC()
}

// GetInbox is GET /internal/v1/ops/inbox.
//
// Defaults to the STUCK set — every event that is not processed — because that is
// the question an operator actually has. `?min_age_seconds=` narrows it to
// events old enough to be a real problem, and `?state=` is available for the
// rarer case of asking about one state specifically.
func (o *OpsAPI) GetInbox(c *gin.Context) {
	now := o.now()
	q := billing.InboxQuery{Now: now, Limit: intQuery(c, "limit", 100)}
	if raw := strings.TrimSpace(c.Query("state")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			st := billing.InboxState(strings.TrimSpace(part))
			switch st {
			case billing.InboxReceived, billing.InboxProcessing, billing.InboxProcessed, billing.InboxFailed:
				q.States = append(q.States, st)
			default:
				writeError(c, billing.ErrInvalidRequest("unknown inbox state "+string(st)))
				return
			}
		}
	}
	if secs := intQuery(c, "min_age_seconds", 0); secs > 0 {
		q.MinAge = time.Duration(secs) * time.Second
	}
	events, err := o.Store.ListInboxEvents(c.Request.Context(), q)
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]opsInboxResponse, 0, len(events))
	for _, e := range events {
		out = append(out, opsInboxToDTO(e, now))
	}
	c.JSON(http.StatusOK, gin.H{"events": out, "count": len(out), "as_of": now})
}

// GetDeposits is GET /internal/v1/ops/deposits.
//
// Nonterminal deposits with their ages, ordered oldest-first, which is the queue
// an operator works. It ignores the per-deposit backoff on purpose: the backoff
// governs when the MACHINE retries, and a human asking what is stuck should see
// the deposit that is not due for another six hours — that is precisely the one
// worth looking at.
func (o *OpsAPI) GetDeposits(c *gin.Context) {
	now := o.now()
	q := billing.DepositSweepQuery{
		Limit: intQuery(c, "limit", 100),
		// OLDEST FIRST, not the sweep's backoff order. Age is the symptom an
		// operator is looking at, and the backoff actively fights that ordering:
		// the oldest deposit has failed the most times, so it has the largest
		// `next_reconcile_at` and would sort last.
		OldestFirst: true,
		// PARKED deposits are exactly what this listing is for. The sweeps exclude
		// them — that is what parking means — so if the operator view excluded them
		// too, the act of handing a deposit to a human would be the act of hiding
		// it from every human.
		IncludeParked: true,
	}
	// The age cutoff goes into the QUERY, not into a loop after it. Filtering in
	// Go would filter rows the LIMIT had already discarded, so
	// `?min_age_seconds=21600` over a backlog of young deposits answered with an
	// empty list — indistinguishable from "nothing is stuck".
	if secs := intQuery(c, "min_age_seconds", 0); secs > 0 {
		q.CreatedBefore = now.Add(-time.Duration(secs) * time.Second)
	}
	deps, err := o.Store.ListNonterminalDeposits(c.Request.Context(), q)
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]opsDepositResponse, 0, len(deps))
	var oldest float64
	for _, d := range deps {
		dto := opsDepositToDTO(d, now)
		if dto.AgeSeconds > oldest {
			oldest = dto.AgeSeconds
		}
		out = append(out, dto)
	}
	c.JSON(http.StatusOK, gin.H{
		"deposits": out, "count": len(out),
		"oldest_age_seconds": oldest, "as_of": now,
	})
}

// opsActor is the AUDITED actor for every mutating ops verb: the authenticated
// ops principal, never a name the request body chose.
//
// # Why one helper rather than a read at each call site
//
// The six older verbs each took `actor` from their own body, so the
// authoritative audit column — `deposits.closed_by`, `payment_events`' replay
// row, `billing_ops_audit.actor`, `refund_orders.actor` — held caller-supplied
// text. Anyone holding the ops token could file a refund as somebody else, and
// the audit trail would agree with them. That is a small hole behind a
// cluster-private token, and it is the wrong shape for the column an
// investigation starts from.
//
// The activation verb (opsactivation.go) already did this correctly, and the
// point of lifting it into one helper is the SEVENTH verb: a rule that lives at
// six call sites is a rule the next author copies from whichever one they happen
// to read.
//
// # What the principal is, honestly
//
// ServiceTokenAuth sets `realm:<first 4 bytes of the token digest>` — WHICH
// configured secret acted, never who held it. A shared token has no per-person
// identity and a fingerprint is the honest amount of one; the point is that it
// is unforgeable by the caller, which body text is not.
//
// It fails CLOSED. Empty is unreachable behind ServiceTokenAuth — every ops
// route is mounted inside that group (server.go mountOpsAPI) — and it is
// asserted rather than defaulted because the alternative is an audit row that
// records nothing, which is worse than a refused request.
func opsActor(c *gin.Context) (string, bool) {
	actor := strings.TrimSpace(servicePrincipal(c))
	return actor, actor != ""
}

// writeMissingOpsActor is the shared refusal for that unreachable case. It is a
// 500 rather than a 401: reaching a handler with no principal means the route
// was mounted outside ServiceTokenAuth, which is our bug and not the caller's.
func writeMissingOpsActor(c *gin.Context) {
	writeError(c, billing.ErrInternal("no authenticated ops principal on this request", nil))
}

// opsActionRequest is the shared shape of the mutating verbs.
type opsActionRequest struct {
	// OnBehalfOf is the human an operator is acting for — a support ticket's
	// requester, the engineer who asked. It is DESCRIPTIVE and never the audit
	// actor: it is caller-supplied, so it records a claim rather than a fact.
	//
	// `Actor` is the same field under its old name, kept so the existing ops
	// scripts and runbook curl lines keep working, and folded into OnBehalfOf
	// below. It is accepted, logged, returned and stored as `on_behalf_of` — and
	// it no longer reaches the actor column.
	OnBehalfOf string `json:"on_behalf_of"`
	Actor      string `json:"actor"`
	Reason     string `json:"reason"`
	// CheckoutSessionID is the provider session an operator FOUND during review,
	// for the re-read verb only. It matters because every automatic park happens
	// to a deposit with no session recorded — so without it, the recovery verb
	// would refuse every parked deposit for exactly the reason it was parked.
	//
	// "No session recorded" is a fact about our row, not about the provider: an
	// ambiguous success leaves a session at Stripe with its response lost, and a
	// human searching by customer, amount and time is the only thing that can
	// find it. It is not trusted — it is re-read through our own credential and
	// must carry this deposit's product binding before anything is written.
	CheckoutSessionID string `json:"checkout_session_id"`
	// ProviderPaymentID is the same for a provider with no session object (plan
	// §5.5): the payment intent the operator found. Verified through our
	// credential and the product binding exactly as a session is; the one
	// difference is that an unpaid intent that verifies is BOUND rather than
	// refused, so the abandonment path can cancel it. At most one of the two.
	ProviderPaymentID string `json:"provider_payment_id"`
}

// onBehalfOf collapses the two spellings of the descriptive name, preferring the
// new one. Empty is ordinary — most operators are acting for themselves.
func (r opsActionRequest) onBehalfOf() string {
	if v := strings.TrimSpace(r.OnBehalfOf); v != "" {
		return v
	}
	return strings.TrimSpace(r.Actor)
}

// maxOnBehalfOfLen is the bound the schema puts on the two `on_behalf_of`
// columns (`CHECK length BETWEEN 1 AND 255`). It is checked HERE, before the
// verb runs, because the alternative is the constraint firing inside the
// ledger's commit — where an unknown constraint name becomes a bare 500 on a
// recovery verb (manual close, reconcile, refund, dispute close) for what is a
// caller's typo. The store still names the constraints (constraintRules) as the
// backstop; this is the front door.
const maxOnBehalfOfLen = 255

// requireOnBehalfOfFits refuses a descriptive name the columns cannot hold, and
// writes the refusal itself. Empty passes: the column is nullable and most
// operators act for themselves. Length is counted in characters, matching
// Postgres length(text) on the CHECK.
func requireOnBehalfOfFits(c *gin.Context, onBehalfOf string) bool {
	if utf8.RuneCountInString(onBehalfOf) <= maxOnBehalfOfLen {
		return true
	}
	writeError(c, billing.ErrInvalidRequest(fmt.Sprintf(
		"on_behalf_of is too long: at most %d characters", maxOnBehalfOfLen)))
	return false
}

// bindOpsAction reads and validates the shared body plus the verified actor, and
// writes the refusal itself. `why` completes the sentence "reason is required:
// …" for the verb being called, because a generic message on a financial verb
// tells an operator nothing about which decision they are being asked to justify.
//
// REASON stays REQUIRED and ACTOR stops being a body field. The two requirements
// were always about different things: the reason is a judgement only the human
// can supply, and the actor is a fact only the request can supply.
func (o *OpsAPI) bindOpsAction(c *gin.Context, why string) (opsActionRequest, string, bool) {
	var req opsActionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return req, "", false
	}
	actor, ok := o.requireReasonAndActor(c, req.Reason, why)
	if !ok {
		return req, "", false
	}
	if !requireOnBehalfOfFits(c, req.onBehalfOf()) {
		return req, "", false
	}
	return req, actor, true
}

// requireReasonAndActor is THE audit rule for a mutating ops verb, in one place:
// a reason the human supplied, and an actor only the verified request can supply.
//
// Separate from bindOpsAction because the refund verb carries its own body type
// (`opsRefundRequest`, which adds `requested_amount`) and so cannot share the
// bind — but it must not therefore carry its own COPY of the rule. Two
// implementations of "who is audited for moving a customer's money" is how the
// next verb added inherits the wrong one.
func (o *OpsAPI) requireReasonAndActor(c *gin.Context, reason, why string) (string, bool) {
	if strings.TrimSpace(reason) == "" {
		writeError(c, billing.ErrInvalidRequest("reason is required: "+why))
		return "", false
	}
	actor, ok := opsActor(c)
	if !ok {
		writeMissingOpsActor(c)
		return "", false
	}
	return actor, true
}

// PostInboxReplay is POST /internal/v1/ops/inbox/:providerEventId/replay.
//
// It re-opens a non-processed event so the drain picks it up immediately. It is
// idempotent BY CONSTRUCTION rather than by checking: the settlement command it
// re-triggers is keyed on the deposit, so the ledger refuses a second effect
// (LG-7) however many times the button is pressed. That property is what makes a
// replay button safe to expose at all — a repair tool whose safety depends on the
// operator pressing it once is not a repair tool.
func (o *OpsAPI) PostInboxReplay(c *gin.Context) {
	req, actor, ok := o.bindOpsAction(c,
		"an unattributed replay is indistinguishable from a bug")
	if !ok {
		return
	}
	ev, err := o.Store.ReplayInboxEvent(c.Request.Context(),
		c.Param("providerEventId"), actor, req.onBehalfOf(), req.Reason, o.now())
	if err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("event_id", ev.ProviderEventID).
		Str("actor", actor).
		Str("on_behalf_of", req.onBehalfOf()).
		Str("reason", req.Reason).
		Msg("operator re-opened a provider inbox event")
	c.JSON(http.StatusOK, gin.H{"event": opsInboxToDTO(ev, o.now()), "replayed": true})
}

// PostDepositClose is POST /internal/v1/ops/deposits/:depositId/close.
//
// The operator's terminal verdict on a deposit the provider will never resolve.
// It stops the sweep and it does NOT touch `payment_status` — the status keeps
// recording the provider's last word, and the close records that a human stopped
// asking. It refuses a credited deposit, because a credited deposit is already
// resolved and there is nothing for a human to decide.
func (o *OpsAPI) PostDepositClose(c *gin.Context) {
	req, actor, ok := o.bindOpsAction(c,
		"a manual close is a financial decision and it is audited")
	if !ok {
		return
	}
	dep, err := o.Store.CloseDepositManually(c.Request.Context(), billing.CloseDepositCommand{
		DepositID:  c.Param("depositId"),
		Actor:      actor,
		OnBehalfOf: req.onBehalfOf(),
		Reason:     req.Reason,
		Now:        o.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("deposit_id", dep.DepositID).
		Str("billing_subject_id", dep.SubjectID).
		Str("actor", actor).
		Str("on_behalf_of", req.onBehalfOf()).
		Str("reason", req.Reason).
		Str("payment_status", string(dep.PaymentStatus)).
		Msg("operator manually closed a deposit")
	c.JSON(http.StatusOK, gin.H{"deposit": opsDepositToDTO(dep, o.now()), "closed": true})
}

// PostDepositReconcile is POST /internal/v1/ops/deposits/:depositId/reconcile.
//
// The operator's "ask the provider now". It is the recovery path for the two
// states nothing automatic will resolve:
//
//   - a PARKED deposit, where the machine stopped because every remaining
//     automatic action was unsafe (a crashed create past the provider's
//     idempotency retention, where a re-drive could leave two payable sessions);
//   - a payment that settled AFTER its late-settlement grace window closed, which
//     the sweep no longer looks at by design.
//
// Both used to have only one operator verb available — the manual close — and a
// close is not payment recovery. It records that a human stopped asking, credits
// nothing, and would turn a real late payment into an abandoned one with an audit
// trail saying it was handled.
//
// It un-parks, audits, and then re-reads the provider. It cannot create a
// session: an operator asking about a payment is not authorising a new way to
// pay.
func (o *OpsAPI) PostDepositReconcile(c *gin.Context) {
	req, actor, ok := o.bindOpsAction(c, "this verb can move money, so it is audited")
	if !ok {
		return
	}
	if o.Reconciler == nil {
		writeError(c, billing.ErrInternal("no reconciler is wired into the ops surface", nil))
		return
	}
	depositID := c.Param("depositId")
	candidate := strings.TrimSpace(req.CheckoutSessionID)
	candidateIntent := strings.TrimSpace(req.ProviderPaymentID)
	if candidate != "" && candidateIntent != "" {
		writeError(c, billing.ErrInvalidRequest("offer either checkout_session_id or provider_payment_id, not both"))
		return
	}
	// The REQUEST is audited first, before anything is read or written, so the
	// attempt is attributable whether or not it succeeds. Auditing on success
	// records only the attempts that worked, which is the opposite of what an
	// audit trail is for — and on this verb the failed attempts are the
	// interesting ones (a wrong session id offered for a parked deposit).
	//
	// It does NOT un-park. Un-parking to attempt a read was the defect: every
	// automatic park is a session-less deposit, so the read would refuse for the
	// reason the deposit was parked, and the un-park would put it back in a sweep
	// that immediately re-parks and re-pages. Nothing leaves the parked state
	// until evidence changes, and the only thing that can change it is a verified
	// session — which the settlement then binds, un-parks and credits in one
	// transaction.
	if _, err := o.Store.RecordOperatorReconcile(c.Request.Context(), billing.OperatorReconcileCommand{
		DepositID: depositID, Actor: actor, OnBehalfOf: req.onBehalfOf(), Reason: req.Reason,
		CandidateSessionID: candidate, CandidatePaymentIntentID: candidateIntent, Now: o.now(),
	}); err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("deposit_id", depositID).
		Str("actor", actor).
		Str("on_behalf_of", req.onBehalfOf()).
		Str("reason", req.Reason).
		Str("candidate_session_id", candidate).
		Str("candidate_payment_id", candidateIntent).
		Msg("operator asked for an authoritative provider re-read")

	dep, err := o.Reconciler.ReconcileNow(c.Request.Context(), depositID,
		billing.ReconcileCandidate{SessionID: candidate, PaymentIntentID: candidateIntent})
	if err != nil {
		// The audit row stands, and the deposit is exactly as it was — parked if it
		// was parked. The operator can look again and offer a different session.
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"deposit":    opsDepositToDTO(dep, o.now()),
		"reconciled": true,
		// What the operator actually wants to know, without having to read the
		// four aggregates: did this recover the money?
		"credited": dep.CreditedPrincipal.IsPositive(),
	})
}

// GetDisputes is GET /internal/v1/ops/disputes.
//
// Open disputes with their ages and the wallet freeze state beside each one,
// oldest first — the queue an operator works, and the same ordering the deposit
// listing uses for the same reason: age is the symptom.
//
// `?state=all` widens it to closed disputes, which is what a finance question
// ("what did we lose to chargebacks last month") needs.
func (o *OpsAPI) GetDisputes(c *gin.Context) {
	now := o.now()
	q := billing.DisputeQuery{
		OpenOnly:  strings.TrimSpace(c.Query("state")) != "all",
		SubjectID: strings.TrimSpace(c.Query("billing_subject_id")),
		Now:       now,
		Limit:     intQuery(c, "limit", 100),
	}
	if secs := intQuery(c, "min_age_seconds", 0); secs > 0 {
		q.MinAge = time.Duration(secs) * time.Second
	}
	rows, err := o.Disputes.ListDisputes(c.Request.Context(), q)
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]opsDisputeResponse, 0, len(rows))
	var oldest float64
	var frozen int
	for _, r := range rows {
		dto := opsDisputeToDTO(r, now)
		if dto.AgeSeconds > oldest {
			oldest = dto.AgeSeconds
		}
		if dto.WalletFrozen {
			frozen++
		}
		out = append(out, dto)
	}
	c.JSON(http.StatusOK, gin.H{
		"disputes": out, "count": len(out),
		"frozen_wallets": frozen, "oldest_age_seconds": oldest, "as_of": now,
	})
}

// GetFreezeHolds is GET /internal/v1/ops/wallets/:billingSubjectId/freeze-holds.
//
// It answers the question a frozen customer's support ticket actually asks: WHY,
// and what would have to happen for it to end. `?history=1` includes released
// holds, which is what tells an operator whether a wallet has been frozen and
// thawed repeatedly.
func (o *OpsAPI) GetFreezeHolds(c *gin.Context) {
	now := o.now()
	subject := c.Param("billingSubjectId")
	activeOnly := strings.TrimSpace(c.Query("history")) == ""
	holds, err := o.Disputes.ListFreezeHolds(c.Request.Context(), subject, activeOnly)
	if err != nil {
		writeError(c, err)
		return
	}
	out := make([]opsFreezeHoldResponse, 0, len(holds))
	active := 0
	for _, h := range holds {
		if h.Active() {
			active++
		}
		out = append(out, opsFreezeHoldToDTO(h, now))
	}
	c.JSON(http.StatusOK, gin.H{
		"billing_subject_id": subject,
		"holds":              out,
		"active_holds":       active,
		"frozen":             active > 0,
		"as_of":              now,
	})
}

// PostDisputeClose is POST /internal/v1/ops/disputes/:disputeId/close.
//
// The audited manual verb for a terminal state the webhook missed — a lost
// `charge.dispute.closed`, an endpoint reconfigured mid-dispute, a deploy that
// dropped a delivery. It re-reads the provider FIRST and refuses unless the
// provider reports a terminal verdict, so it records a verdict rather than
// reaching one.
//
// The request is audited BEFORE the read, so the attempt is attributable whether
// or not it succeeds — on this verb the failed attempts are the interesting ones
// (an operator trying to close a dispute the provider still has open).
func (o *OpsAPI) PostDisputeClose(c *gin.Context) {
	req, actor, ok := o.bindOpsAction(c,
		"closing a dispute can compensate a reversal, so it is audited")
	if !ok {
		return
	}
	if o.DisputeCloser == nil {
		writeError(c, billing.ErrInternal("no dispute closer is wired into the ops surface", nil))
		return
	}
	disputeID := c.Param("disputeId")
	if err := o.Disputes.RecordDisputeOpsAction(c.Request.Context(), billing.DisputeOpsAuditCommand{
		Action:     "dispute_manual_close",
		DisputeID:  disputeID,
		Actor:      actor,
		OnBehalfOf: req.onBehalfOf(),
		Reason:     req.Reason,
		Now:        o.now(),
	}); err != nil {
		writeError(c, err)
		return
	}
	res, err := o.DisputeCloser.CloseDisputeManually(c.Request.Context(), disputeID, actor, req.Reason)
	if err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("dispute_id", disputeID).
		Str("actor", actor).
		Str("on_behalf_of", req.onBehalfOf()).
		Str("reason", req.Reason).
		Str("state", string(res.Dispute.State)).
		Bool("compensated", res.Compensated).
		Bool("debited", res.Debited).
		Msg("operator manually closed a dispute")
	c.JSON(http.StatusOK, gin.H{
		"dispute_id":     res.Dispute.DisputeID,
		"state":          string(res.Dispute.State),
		"compensated":    res.Compensated,
		"debited":        res.Debited,
		"thawed_wallet":  res.ThawedWallet,
		"freeze_holds":   res.RemainingFreezes,
		"wallet_frozen":  res.Wallet.Frozen(),
		"closed":         res.Dispute.State.Terminal(),
		"as_of":          o.now(),
		"compensated_at": res.Dispute.CompensatedAt,
	})
}

// PostFreezeOverride is
// POST /internal/v1/ops/wallets/:billingSubjectId/freeze-override.
//
// The ONLY way to clear a freeze hold by hand, and it clears all of them. It
// exists because two hold kinds have no automatic release — `legacy`, recorded
// for a wallet that was frozen before the holds table existed, and any hold whose
// owner is a dispute the provider will never resolve.
//
// It does NOT touch the dispute rows. The dispute is still open at the provider,
// and pretending otherwise is what the manual-close verb refuses to do; this verb
// says "let this customer trade again", which is a different and smaller claim.
//
// How long it lasts is worth knowing before using it. The override is recorded on
// the holds it releases, so the redeliveries and reconcile passes that keep finding
// those disputes open will NOT re-freeze the wallet. What supersedes it is new
// money: if one of those disputes is an inquiry that later escalates and the
// provider takes the funds, that withdrawal post-dates this decision and the wallet
// freezes again — under the same dispute id, with the withdrawal in the log.
func (o *OpsAPI) PostFreezeOverride(c *gin.Context) {
	req, actor, ok := o.bindOpsAction(c,
		"an override releases holds this process did not place")
	if !ok {
		return
	}
	subject := c.Param("billingSubjectId")
	if err := o.Disputes.RecordDisputeOpsAction(c.Request.Context(), billing.DisputeOpsAuditCommand{
		Action:     "wallet_freeze_override",
		DisputeID:  subject,
		Actor:      actor,
		OnBehalfOf: req.onBehalfOf(),
		Reason:     req.Reason,
		Now:        o.now(),
	}); err != nil {
		writeError(c, err)
		return
	}
	res, err := o.Disputes.ReleaseFreezeHold(c.Request.Context(), billing.ReleaseFreezeHoldCommand{
		SubjectID: subject,
		Reason:    req.Reason,
		Actor:     actor,
		Force:     true,
		Now:       o.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("billing_subject_id", subject).
		Str("actor", actor).
		Str("on_behalf_of", req.onBehalfOf()).
		Str("reason", req.Reason).
		Strs("released_holds", res.ReleasedHolds).
		Bool("thawed", res.ThawedWallet).
		Msg("operator overrode a wallet freeze")
	c.JSON(http.StatusOK, gin.H{
		"billing_subject_id": subject,
		"released_holds":     res.ReleasedHolds,
		"thawed":             res.ThawedWallet,
		"frozen":             res.Wallet.Frozen(),
		"as_of":              o.now(),
	})
}

// intQuery reads a bounded integer query parameter.
//
// A malformed value falls back to the default rather than 422-ing. This is an
// operator tool read from a browser address bar, and refusing the whole listing
// because `limit=abc` was typed is unhelpful in a way a money endpoint's
// strictness would not be — nothing here writes.
// maxOpsQueryLimit bounds every ops list query. It is a defence-in-depth cap,
// not a paging contract: the surface is already behind an ops token.
const maxOpsQueryLimit = 1000

func intQuery(c *gin.Context, name string, def int) int {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return def
	}
	// CLAMPED. A malformed value already falls back to the default, but an
	// arbitrarily large positive one passed straight through to the list queries.
	// Low risk behind the ops token, and free to close: nothing on this surface
	// has a legitimate reason to ask for more than a page of rows at a time.
	if v > maxOpsQueryLimit {
		return maxOpsQueryLimit
	}
	return v
}
