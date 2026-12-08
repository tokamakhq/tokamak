package adminusers

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/responses"
)

// lifecycleCtx tags the request context with the acting principal so the
// organization service can attribute the A0 BS-16 lifecycle facts it emits.
//
// It is a helper rather than four inline calls so a new lifecycle endpoint gets
// attribution by copying one line, and so "which principal" is answered in one
// place. An unattributable caller leaves the context untagged and the event
// records organization.ActorUnknown — visible in billing's audit trail rather
// than silently blank.
func lifecycleCtx(c *gin.Context) context.Context {
	ctx := c.Request.Context()
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		return ctx
	}
	return organization.WithActor(ctx, strconv.FormatUint(uint64(user.ID), 10))
}

// organizationDTO is the platform-admin view of an organization.
type organizationDTO struct {
	ID              uint            `json:"id"`
	PublicID        string          `json:"public_id"`
	Name            string          `json:"name"`
	Slug            string          `json:"slug"`
	IsDefault       bool            `json:"is_default"`
	Archived        bool            `json:"archived"`
	ArchivedAt      *string         `json:"archived_at,omitempty"`
	EnabledFeatures map[string]bool `json:"enabled_features"`
	InternalModel   string          `json:"internal_model"`
	// OwnerID is the org's owner. Absent means the org is orphaned — the
	// platform can reassign one with POST /v1/admin/organizations/:id/owner,
	// and impersonate-owner has no target until it does.
	OwnerID   *uint  `json:"owner_id,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func toOrganizationDTO(o organization.Organization) organizationDTO {
	dto := organizationDTO{
		ID:              o.ID,
		PublicID:        o.PublicID,
		Name:            o.Name,
		Slug:            o.Slug,
		IsDefault:       o.IsDefault,
		Archived:        o.ArchivedAt != nil,
		EnabledFeatures: o.ResolvedFeatures(),
		InternalModel:   o.InternalModel,
		OwnerID:         o.OwnerID,
		CreatedAt:       o.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:       o.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	}
	if o.ArchivedAt != nil {
		s := o.ArchivedAt.Format("2006-01-02T15:04:05Z")
		dto.ArchivedAt = &s
	}
	return dto
}

// ListOrganizations returns all organizations (archived included unless
// ?include_archived=false). Platform-admin only (gated at the gateway).
// Optional ?search= narrows by name, slug or public id (case-insensitive) and
// ?limit= caps the answer.
func (h *AdminOrganizationHandler) ListOrganizations(c *gin.Context) {
	includeArchived := c.DefaultQuery("include_archived", "true") != "false"
	orgs, err := h.organizationService.ListOrganizations(c.Request.Context(), includeArchived)
	if err != nil {
		responses.HandleError(c, err, "failed to list organizations")
		return
	}
	// ?search= / ?limit= serve the People directory's Organization picker;
	// without them the full list is returned exactly as before.
	limit, _ := strconv.Atoi(c.Query("limit"))
	orgs = filterOrganizations(orgs, c.Query("search"), limit)
	data := make([]organizationDTO, len(orgs))
	for i := range orgs {
		data[i] = toOrganizationDTO(orgs[i])
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

type createOrganizationRequest struct {
	Name string `json:"name"`
	// Template selects the built-in feature preset: "full_workspace"
	// (default) or "api_only".
	Template string `json:"template"`
	// OwnerEmail names the user who will own the new org. REQUIRED: under the
	// wall an organization with no owner is one nobody can administer and that
	// impersonate-owner cannot enter, so creating one without an owner creates
	// a dead organization. (Self-serve POST /v1/organizations needs no such
	// field — the creator becomes the owner.)
	OwnerEmail string `json:"owner_email"`
}

func (h *AdminOrganizationHandler) CreateOrganization(c *gin.Context) {
	var req createOrganizationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid request body", err, "org-create-bad-body"), "invalid request body")
		return
	}
	if strings.TrimSpace(req.OwnerEmail) == "" {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation,
			"owner_email is required: an organization with no owner cannot be administered by anyone",
			nil, "org-create-no-owner"), "owner_email is required")
		return
	}
	// lifecycleCtx, not the bare request context (billing Q5): it carries the
	// ACTING PRINCIPAL, which the lifecycle fact records as the actor.
	//
	// It does NOT detach from cancellation, and an earlier comment here claimed it
	// did. `lifecycleCtx` layers `context.WithValue` on the same request context,
	// so a client hanging up mid-create still cancels the provisioning call. Making
	// that claim true would need `context.WithoutCancel`, which is a separate
	// decision — a create that outlives its caller has to answer what happens to a
	// half-provisioned subject nobody is waiting on.
	org, err := h.organizationService.CreateOrganization(lifecycleCtx(c), req.Name, req.Template, req.OwnerEmail)
	if err != nil {
		responses.HandleError(c, err, "failed to create organization")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": toOrganizationDTO(*org)})
}

// organizationMembershipDTO is the self-serve view of an organization: the
// org itself plus the caller's role in it.
type organizationMembershipDTO struct {
	organizationDTO
	Role string `json:"role"`
}

func toOrganizationMembershipDTO(m organization.OrganizationMembershipView) organizationMembershipDTO {
	return organizationMembershipDTO{
		organizationDTO: toOrganizationDTO(m.Organization),
		Role:            string(m.Role),
	}
}

// ListOrganizationsSelfServe returns the non-archived organizations the
// caller is a member of, along with their role in each, mounted at GET
// /v1/organizations (no RequireAdmin — distinct from the platform-admin
// ListOrganizations above, which lists every org on the platform).
func (h *AdminOrganizationHandler) ListOrganizationsSelfServe(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok || user == nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeUnauthorized, "authenticated user is required", nil, "org-list-selfserve-no-user"),
			"authenticated user is required")
		return
	}
	memberships, err := h.organizationService.ListOrganizationsForUser(c.Request.Context(), user.ID)
	if err != nil {
		responses.HandleError(c, err, "failed to list organizations")
		return
	}
	data := make([]organizationMembershipDTO, 0, len(memberships))
	for _, membership := range memberships {
		if h.workspaceOrganization == "" || membership.Organization.PublicID == h.workspaceOrganization {
			data = append(data, toOrganizationMembershipDTO(membership))
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

type createOrganizationSelfServeRequest struct {
	Name string `json:"name"`
	// Template selects the built-in feature preset: "full_workspace"
	// (default) or "api_only".
	Template string `json:"template"`
}

// CreateOrganizationSelfServe lets any authenticated user create a brand-new
// organization, mounted at POST /v1/organizations (no RequireAdmin — distinct
// from the platform-admin CreateOrganization above). The caller is granted
// the new org's owner role as part of creation so they land inside the org
// they just made instead of being locked out of it.
func (h *AdminOrganizationHandler) CreateOrganizationSelfServe(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok || user == nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeUnauthorized, "authenticated user is required", nil, "org-create-selfserve-no-user"),
			"authenticated user is required")
		return
	}
	if h.workspaceOrganization != "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeForbidden, "workspace creation is disabled", "fa138d49-91db-4eb3-9582-6357faaad220")
		return
	}
	var req createOrganizationSelfServeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid request body", err, "org-create-selfserve-bad-body"), "invalid request body")
		return
	}
	org, err := h.organizationService.CreateOrganizationForUser(c.Request.Context(), req.Name, req.Template, user.ID)
	if err != nil {
		responses.HandleError(c, err, "failed to create organization")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": toOrganizationDTO(*org)})
}

// GetOrganizationFeatures returns the resolved per-org feature map.
// Platform-admin only (gated at the group level).
func (h *AdminOrganizationHandler) GetOrganizationFeatures(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	features, err := h.organizationService.GetOrganizationFeatures(c.Request.Context(), id)
	if err != nil {
		responses.HandleError(c, err, "failed to get organization features")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"features": features}})
}

type updateOrganizationFeaturesRequest struct {
	Features map[string]bool `json:"features"`
}

// UpdateOrganizationFeatures partially merges the request map into the org's
// feature map and returns the resolved result. Platform-admin only.
func (h *AdminOrganizationHandler) UpdateOrganizationFeatures(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	var req updateOrganizationFeaturesRequest
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Features) == 0 {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "request body must carry a non-empty features map", err,
			"org-features-bad-body"), "invalid request body")
		return
	}
	before, _ := h.organizationService.GetOrganizationFeatures(c.Request.Context(), id)
	features, err := h.organizationService.UpdateOrganizationFeatures(c.Request.Context(), id, req.Features)
	h.auditFeatureToggle(c, id, req.Features, before, err)
	if err != nil {
		responses.HandleError(c, err, "failed to update organization features")
		return
	}
	h.capture.Invalidate(id)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"features": features}})
}

// GetOrganizationInternalModel returns the org's chosen internal/housekeeping
// model id (a ModelCatalog PublicID; empty = platform env default).
func (h *AdminOrganizationHandler) GetOrganizationInternalModel(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	model := h.organizationService.ResolveInternalModel(c.Request.Context(), &id)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"internal_model": model}})
}

type updateOrganizationInternalModelRequest struct {
	// InternalModel is a ModelCatalog PublicID; empty clears the override.
	InternalModel string `json:"internal_model"`
}

// UpdateOrganizationInternalModel sets the org's internal/housekeeping model.
// Platform-admin only (gated at the group level).
func (h *AdminOrganizationHandler) UpdateOrganizationInternalModel(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	var req updateOrganizationInternalModelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid request body", err, "org-internal-model-bad-body"), "invalid request body")
		return
	}
	model, err := h.organizationService.UpdateOrganizationInternalModel(c.Request.Context(), id, req.InternalModel)
	if err != nil {
		responses.HandleError(c, err, "failed to update organization internal model")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"internal_model": model}})
}

type updateOrganizationRequest struct {
	Name string `json:"name"`
}

func (h *AdminOrganizationHandler) UpdateOrganization(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	var req updateOrganizationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid request body", err, "org-update-bad-body"), "invalid request body")
		return
	}
	org, err := h.organizationService.UpdateOrganization(lifecycleCtx(c), id, req.Name)
	if err != nil {
		responses.HandleError(c, err, "failed to update organization")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrganizationDTO(*org)})
}

func (h *AdminOrganizationHandler) ArchiveOrganization(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	org, err := h.organizationService.ArchiveOrganization(lifecycleCtx(c), id)
	if err != nil {
		responses.HandleError(c, err, "failed to archive organization")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrganizationDTO(*org)})
}

func (h *AdminOrganizationHandler) UnarchiveOrganization(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	org, err := h.organizationService.UnarchiveOrganization(lifecycleCtx(c), id)
	if err != nil {
		responses.HandleError(c, err, "failed to unarchive organization")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrganizationDTO(*org)})
}

type addOrganizationAdminRequest struct {
	Email string `json:"email"`
}

func (h *AdminOrganizationHandler) AddOrganizationAdmin(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	var req addOrganizationAdminRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid request body", err, "org-add-admin-bad-body"), "invalid request body")
		return
	}
	var actingUserID uint
	if u, ok := contract.AppUserFromContext(c); ok && u != nil {
		actingUserID = u.ID
	}
	member, err := h.organizationService.AddOrganizationAdmin(c.Request.Context(), id, req.Email, actingUserID)
	if err != nil {
		responses.HandleError(c, err, "failed to add organization admin")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.memberDTOWithOwnership(c.Request.Context(), id, *member)})
}

type setOrganizationOwnerRequest struct {
	Email string `json:"email"`
}

// SetOrganizationOwner assigns or transfers ownership of an org to the user
// with the given email. Platform-scoped (gated at the gateway): this is the
// recovery path for an org whose owner is gone, and the hand-over path when an
// org changes hands. The previous owner keeps their membership as an admin.
//
// POST /v1/admin/organizations/:id/owner
func (h *AdminOrganizationHandler) SetOrganizationOwner(c *gin.Context) {
	id, ok := parseOrgID(c)
	if !ok {
		return
	}
	var req setOrganizationOwnerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid request body", err, "org-set-owner-bad-body"), "invalid request body")
		return
	}
	// Attribute the grant to the operator performing it, not to the incoming
	// owner — otherwise the RBAC audit trail reads as a self-promotion.
	var actingUserID uint
	if u, ok := contract.AppUserFromContext(c); ok && u != nil {
		actingUserID = u.ID
	}
	member, err := h.organizationService.SetOrganizationOwner(c.Request.Context(), id, req.Email, actingUserID)
	if err != nil {
		responses.HandleError(c, err, "failed to set organization owner")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.memberDTOWithOwnership(c.Request.Context(), id, *member)})
}

// memberDTOWithOwnership renders a member and marks whether they are the org's
// owner. The roster row itself carries role "admin" for an owner, so a
// mutation response that omitted this would report is_owner=false for the very
// member the call just made the owner.
func (h *AdminOrganizationHandler) memberDTOWithOwnership(ctx context.Context, orgID uint, member organization.Member) organizationMemberDTO {
	dto := toOrganizationMemberDTO(member)
	if org, err := h.organizationService.GetOrganizationByID(ctx, orgID); err == nil && org != nil {
		dto.IsOwner = org.OwnerID != nil && *org.OwnerID == member.UserID
	}
	return dto
}

// parseOrgID extracts the :id path param, writing a 400 on failure.
func parseOrgID(c *gin.Context) (uint, bool) {
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id64 == 0 {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid organization id", err, "org-bad-id"), "invalid organization id")
		return 0, false
	}
	return uint(id64), true
}

// auditFeatureToggle records a platform feature change: who, which org, the
// requested keys and their values before. Toggles used to leave no record.
func (h *AdminOrganizationHandler) auditFeatureToggle(c *gin.Context, orgID uint, requested map[string]bool, before map[string]bool, err error) {
	if h.audit == nil {
		return
	}
	prior := map[string]bool{}
	for k := range requested {
		prior[k] = before[k]
	}
	entry := audit.AdminAuditEntry{Action: "organization.features.update", Resource: "organization",
		ResourceID: strconv.FormatUint(uint64(orgID), 10), Payload: gin.H{"before": prior, "after": requested},
		StatusCode: http.StatusOK, IPAddress: c.ClientIP(), UserAgent: c.Request.UserAgent(), Error: err}
	if err != nil {
		entry.StatusCode = http.StatusBadRequest
	}
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		entry.AdminUserID, entry.AdminEmail = strconv.FormatInt(ar.Principal.ID, 10), ar.Principal.Email
	}
	h.audit.Log(c.Request.Context(), entry)
}
