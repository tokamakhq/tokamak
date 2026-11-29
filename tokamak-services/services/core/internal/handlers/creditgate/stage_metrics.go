package creditgate

import (
	"errors"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/usagelimits"
	middlewares "tokamak/core/internal/middleware"
)

// observeLimitReserve records the usage_limit_reserve admission stage for a
// reservation billing does not authorize: a typed limit breach is
// the customer's answer, any other failure is an error.
func observeLimitReserve(c *gin.Context, start time.Time, err error) {
	if !middlewares.AdmissionTimed(c) {
		return
	}
	outcome := inferencemetrics.OutcomeOK
	if err != nil {
		outcome = inferencemetrics.OutcomeError
		var breach *usagelimits.LimitExceededError
		if errors.As(err, &breach) {
			outcome = inferencemetrics.OutcomeRejected
		}
	}
	inferencemetrics.ObserveAdmissionSince(inferencemetrics.AdmissionUsageLimitReserve, outcome, start)
}

// observeCreditAuthorize records the credit_authorize admission stage: the
// coordinator's admission, which with billing enabled also takes the
// usage-limit reservation in the same transaction.
func observeCreditAuthorize(c *gin.Context, start time.Time, dec billingadmission.Decision, err error) {
	if !middlewares.AdmissionTimed(c) {
		return
	}
	outcome := inferencemetrics.OutcomeOK
	switch {
	case err != nil:
		outcome = inferencemetrics.OutcomeError
	case dec.LimitExceeded() || !dec.Proceed:
		outcome = inferencemetrics.OutcomeRejected
	}
	inferencemetrics.ObserveAdmissionSince(inferencemetrics.AdmissionCreditAuthorize, outcome, start)
}
