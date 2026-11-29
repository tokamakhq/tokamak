package usage

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"tokamak/contract"
	"tokamak/core/internal/domain/notificationwebhook"
	"tokamak/core/internal/responses"
)

func (h *UsageHandler) BudgetWebhook(c *gin.Context) {
	authorized, present := contract.AuthorizedRequestFromContext(c)
	if !present || (authorized.Principal.APIKeyID != "" && authorized.Principal.KeyClass != contract.KeyClassManagement) {
		c.JSON(http.StatusForbidden, gin.H{"error": "use a session or management key"})
		return
	}
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return
	}
	if h.budgetAlerts == nil || h.budgetAlerts.Webhooks == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "webhooks are not configured"})
		return
	}
	var settings notificationwebhook.Settings
	var err error
	if c.Request.Method == http.MethodPut {
		var input notificationwebhook.Input
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid webhook configuration"})
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid webhook configuration"})
			return
		}
		settings, err = h.budgetAlerts.Webhooks.Save(c.Request.Context(), orgID, input)
	} else {
		settings, err = h.budgetAlerts.Webhooks.Get(c.Request.Context(), orgID)
	}
	if errors.Is(err, notificationwebhook.ErrInvalid) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "use HTTPS port 443 without credentials/query/fragment and a 32–256 byte signing secret"})
		return
	}
	if err != nil {
		responses.HandleError(c, err, "webhook settings unavailable")
		return
	}
	c.JSON(http.StatusOK, settings)
}
