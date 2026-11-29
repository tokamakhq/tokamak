package adminconfig

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"tokamak/contract/configenv"
)

func (handler *Handler) Environment(ctx *gin.Context) {
	report := configenv.CurrentReport()
	if report == nil {
		ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": "environment report unavailable"})
		return
	}
	requestContext, cancel := context.WithTimeout(ctx.Request.Context(), 3*time.Second)
	defer cancel()
	view, err := handler.service.Environment(requestContext, report.Environment)
	if err != nil {
		ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": "environment reports unavailable"})
		return
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, view)
}
