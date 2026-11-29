package httpapi

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"tokamak/contract"
	"tokamak/contract/configenv"
)

func registerEnvironmentReport(group *gin.RouterGroup) {
	contract.NewRegistrar(group, nil, contract.ServiceBilling, nil).Register(http.MethodGet, "/environment-report", contract.RoutePolicy{
		AuthzKind: contract.AuthzAuthOnly, TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind: contract.ScopeNone, ScopeSource: contract.ScopeNotApplicable,
	}, func(ctx *gin.Context) {
		report := configenv.CurrentReport()
		if report == nil {
			ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": "environment report unavailable"})
			return
		}
		ctx.Header("Cache-Control", "no-store")
		ctx.JSON(http.StatusOK, report)
	})
}
