package internalapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"tokamak/contract"
	"tokamak/contract/configenv"
)

func (handler *Handler) EnvironmentReport(ctx *gin.Context) {
	authorized, ok := contract.AuthorizedRequestFromContext(ctx)
	if !ok || authorized.Permission != contract.PurposeCoreAccess || authorized.Principal.Type != contract.PrincipalService ||
		authorized.Principal.ID != 0 || authorized.Principal.Email != "tokamak-gateway@corp.test" {
		writeError(ctx, http.StatusForbidden, "gateway service identity required")
		return
	}
	local := configenv.CurrentReport()
	if local == nil {
		writeError(ctx, http.StatusServiceUnavailable, "environment reports unavailable")
		return
	}
	ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, 1<<20)
	decoder := json.NewDecoder(ctx.Request.Body)
	decoder.DisallowUnknownFields()
	var report configenv.Report
	if err := decoder.Decode(&report); err != nil {
		writeError(ctx, http.StatusBadRequest, "invalid environment report")
		return
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		writeError(ctx, http.StatusBadRequest, "invalid environment report")
		return
	}
	if err := configenv.ValidateReport(&report, "gateway", local.Environment); err != nil {
		writeError(ctx, http.StatusBadRequest, "invalid environment report")
		return
	}
	requestContext, cancel := context.WithTimeout(ctx.Request.Context(), 3*time.Second)
	defer cancel()
	if err := handler.runtimeConfig.SaveEnvironmentReport(requestContext, report, "gateway", local.Environment); err != nil {
		writeError(ctx, http.StatusServiceUnavailable, "environment reports unavailable")
		return
	}
	ctx.Status(http.StatusNoContent)
}
