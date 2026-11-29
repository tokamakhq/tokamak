package passthrough

import (
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/inferencemetrics"
	middlewares "tokamak/core/internal/middleware"
)

// ModelResolutionOutcome classifies a dialect handler's provider-model
// selection for the model_resolution admission stage: found on the platform
// catalog is ok, an unknown model is rejected (it may still be served by the
// organization's own key, which byok_route times), and any other resolver
// failure is an error.
func ModelResolutionOutcome(err error, platformRoutable bool) inferencemetrics.Outcome {
	switch {
	case err == nil && platformRoutable:
		return inferencemetrics.OutcomeOK
	case err == nil || platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound):
		return inferencemetrics.OutcomeRejected
	default:
		return inferencemetrics.OutcomeError
	}
}

// ObserveModelResolution records the model_resolution stage (`tokamak/auto`
// routing plus provider-model selection) from start.
func ObserveModelResolution(c *gin.Context, start time.Time, outcome inferencemetrics.Outcome) {
	middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionModelResolution, outcome, start)
}
