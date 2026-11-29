package outcomes

import (
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/responses"
)

func (h *Handler) GitHubWebhook(c *gin.Context) {
	if h.svc.GitHub == nil {
		c.Status(503)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.Status(413)
		return
	}
	err = h.svc.GitHub.Receive(c.Request.Context(), c.GetHeader("X-GitHub-Event"), c.GetHeader("X-GitHub-Delivery"), c.GetHeader("X-Hub-Signature-256"), body)
	if err != nil {
		responses.HandleError(c, err, "GitHub evidence delivery failed")
		return
	}
	c.Status(202)
}
func managementCredential(c *gin.Context) bool {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || (ar.Principal.APIKeyID != "" && ar.Principal.KeyClass != contract.KeyClassManagement) {
		c.AbortWithStatusJSON(403, gin.H{"error": "session or management credential required"})
		return false
	}
	return true
}
func (h *Handler) MapGitHub(c *gin.Context) {
	if !managementCredential(c) {
		return
	}
	a, ok := actorOf(c)
	if !ok {
		return
	}
	if h.svc.GitHub == nil {
		c.JSON(503, gin.H{"error": "GitHub App is not configured"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var m outcome.GitHubMapping
	if err := c.ShouldBindJSON(&m); err != nil {
		c.Status(400)
		return
	}
	if err := h.svc.GitHub.Map(c.Request.Context(), a, m); err != nil {
		responses.HandleError(c, err, "GitHub mapping failed")
		return
	}
	c.Status(201)
}
func (h *Handler) GitHubMappings(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	if h.svc.GitHub == nil {
		c.JSON(200, gin.H{"organization_id": a.OrganizationID, "configured": false, "data": []outcome.GitHubMapping{}})
		return
	}
	rows, err := h.svc.GitHub.Mappings(c.Request.Context(), a.OrganizationID)
	if err != nil {
		responses.HandleError(c, err, "GitHub mapping read failed")
		return
	}
	c.JSON(200, gin.H{"organization_id": a.OrganizationID, "configured": true, "data": rows})
}
func (h *Handler) GitHubEvidence(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	if h.svc.GitHub == nil {
		c.JSON(200, gin.H{"organization_id": a.OrganizationID, "data": []outcome.GitHubEvidence{}})
		return
	}
	rows, err := h.svc.GitHub.Evidence(c.Request.Context(), a.OrganizationID)
	if err != nil {
		responses.HandleError(c, err, "GitHub evidence read failed")
		return
	}
	c.JSON(200, gin.H{"organization_id": a.OrganizationID, "data": rows})
}
func (r *Route) RegisterPublicRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceCore, nil)
	reg.Register(http.MethodPost, "/integrations/github/webhook", contract.RoutePolicy{AuthzKind: contract.AuthzNone, TargetAuthzKind: contract.AuthzNone, ScopeKind: contract.ScopeNone, ScopeSource: contract.ScopeNotApplicable}, r.handler.GitHubWebhook)
}
