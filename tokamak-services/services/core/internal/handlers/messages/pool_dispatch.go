package messages

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/sessionrouting"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/sessionroute"
	middlewares "tokamak/core/internal/middleware"
	messagesrequests "tokamak/core/internal/requests/messages"
)

// credentialSourceHeader tells a debugging client which credential source was
// chosen. Never the credential id.
const credentialSourceHeader = "X-Tokamak-Credential-Source" //nolint:gosec // G101: header or context key name, not a credential

// poolShapeOf reads the two facts the selector needs from the bound request.
func poolShapeOf(req messagesrequests.AnthropicMessagesRequest) claudepool.RequestShape {
	first := req.System.Text
	if first == "" && len(req.System.Blocks) > 0 {
		first = req.System.Blocks[0].Text
	}
	return claudepool.RequestShape{
		Model:            req.Model,
		FirstSystemBlock: first,
	}
}

// beginPool opens the pool session for this request, or returns nil when the
// pool does not apply (off, wrong provider kind, the request is not from Claude
// Code, no usable credential). A nil session is the provider-key path
// everywhere.
func (h *MessagesHandler) beginPool(
	ctx context.Context,
	c *gin.Context,
	provider *domainmodel.Provider,
	providerModel *domainmodel.ProviderModel,
	req messagesrequests.AnthropicMessagesRequest,
	userID uint,
	subject usagelimits.Subject,
) *claudepool.Session {
	if h.claudePool == nil || provider == nil || !h.claudePool.PlatformEnabled() {
		return nil
	}
	shape := poolShapeOf(req)
	if providerModel != nil {
		shape.UpstreamModel = providerModel.ProviderOriginalModelID
	}
	// The org is the usage-limit subject's when one was resolved, otherwise the
	// authenticated principal's — both come from the gin context, never from a
	// header, which is what the pool requires.
	orgID := subject.OrganizationID
	if orgID == nil {
		if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
			id := uint(ar.Principal.OrgID)
			orgID = &id
		}
	}
	// Affinity is per session: HMAC over the org, user, model and the
	// request's routing session key, shared across replicas when Redis is
	// configured. No org means Begin declines anyway.
	var affinity sessionrouting.Key
	if orgID != nil {
		affinity = sessionroute.AffinityKey(c, int64(*orgID), userID, shape.Model) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	}
	// The pool_credential admission stage. A declined session is
	// not a refusal: the provider key serves the request instead.
	poolStart := time.Now()
	defer middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionPoolCredential, inferencemetrics.OutcomeOK, poolStart)
	sess := h.claudePool.Begin(ctx, claudepool.BeginRequest{
		OrgID:             orgID,
		UserID:            userID,
		ProviderKind:      string(provider.Kind),
		ProviderEndpoints: providerEndpointURLs(provider),
		Shape:             shape,
		AffinityKey:       affinity,
	})
	if sess == nil {
		return nil
	}
	// Only when the pool actually took part: the frozen /v1/messages surface
	// must not grow a header on deployments that never enabled the pool. The
	// rotation hook refreshes it when the credential changes, before anything is
	// written to the client.
	c.Header(credentialSourceHeader, string(credentialsource.SourceOf(sess.Credential())))
	return sess
}

// providerEndpointURLs lists EVERY URL the provider row could route to: the
// endpoints list and base_url, because the forwarder falls back to base_url
// when the endpoint list is unhealthy. The pool releases a secret only when all
// of them pass its host allowlist.
func providerEndpointURLs(p *domainmodel.Provider) []string {
	out := []string{}
	for _, ep := range p.GetEndpoints() {
		if ep.URL != "" {
			out = append(out, ep.URL)
		}
	}
	if p.BaseURL != "" {
		out = append(out, p.BaseURL)
	}
	return out
}
