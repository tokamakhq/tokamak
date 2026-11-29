package adminusers

import (
	"context"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/domainmapping"
	"tokamak/core/internal/responses"
)

// DomainMappingService defines the domain operations required by this handler.
type DomainMappingService interface {
	Create(ctx context.Context, sourceDomain, targetDomain string, createdByUserID uint) (*domainmapping.DomainMapping, error)
	Delete(ctx context.Context, id uint) error
	List(ctx context.Context) ([]*domainmapping.DomainMapping, error)
}

// Handler handles HTTP requests for domain mapping management.
type Handler struct {
	service DomainMappingService
}

// NewHandler constructs a new domain mapping handler.
func NewHandler(service DomainMappingService) *Handler {
	return &Handler{service: service}
}

// ListMappings godoc
// @Summary      List all domain mappings
// @Description  Returns all configured domain mappings used for email identity resolution.
// @Tags         Admin
// @Produce      json
// @Success      200  {object}  map[string]interface{}
// @Failure      500  {object}  map[string]string
// @Router       /v1/admin/domain-mappings [get]
func (h *Handler) ListMappings(c *gin.Context) {
	mappings, err := h.service.List(c.Request.Context())
	if err != nil {
		responses.HandleError(c, err, "failed to list domain mappings")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": mappings})
}

type createMappingRequest struct {
	SourceDomain string `json:"source_domain" binding:"required"`
	TargetDomain string `json:"target_domain" binding:"required"`
}

// CreateMapping godoc
// @Summary      Create a domain mapping
// @Description  Creates a new mapping between two email domains for identity resolution.
// @Tags         Admin
// @Accept       json
// @Produce      json
// @Param        body  body      createMappingRequest  true  "Domain mapping request"
// @Success      201   {object}  domainmapping.DomainMapping
// @Failure      400   {object}  map[string]string
// @Failure      409   {object}  map[string]string
// @Failure      500   {object}  map[string]string
// @Router       /v1/admin/domain-mappings [post]
func (h *Handler) CreateMapping(c *gin.Context) {
	var req createMappingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "source_domain and target_domain are required"})
		return
	}

	var createdByUserID uint
	if usr, ok := contract.AppUserFromContext(c); ok && usr != nil {
		createdByUserID = usr.ID
	}

	mapping, err := h.service.Create(c.Request.Context(), req.SourceDomain, req.TargetDomain, createdByUserID)
	if err != nil {
		responses.HandleError(c, err, "failed to create domain mapping")
		return
	}
	c.JSON(http.StatusCreated, mapping)
}

// DeleteMapping godoc
// @Summary      Delete a domain mapping
// @Description  Removes a domain mapping by its numeric ID.
// @Tags         Admin
// @Produce      json
// @Param        id   path      int  true  "Domain mapping ID"
// @Success      200  {object}  map[string]string
// @Failure      400  {object}  map[string]string
// @Failure      500  {object}  map[string]string
// @Router       /v1/admin/domain-mappings/{id} [delete]
func (h *Handler) DeleteMapping(c *gin.Context) {
	rawID := c.Param("id")
	id, err := strconv.ParseUint(rawID, 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain mapping id"})
		return
	}

	if err := h.service.Delete(c.Request.Context(), uint(id)); err != nil {
		responses.HandleError(c, err, "failed to delete domain mapping")
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Domain mapping deleted"})
}
