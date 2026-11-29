package billingattemptrepo

import (
	"context"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/infra/database/dbschema"
)

var _ billingadmission.ExposureReader = (*PostgresRepository)(nil)

// Outstanding reports a subject's un-settled authorized exposure.
//
// IT IS DERIVED FROM THE ROWS, not tracked in a counter, and that choice is what
// makes it survive a restart. A process-local counter forgets every hold it was
// holding when the process died — and the reaper exists precisely because those
// holds outlive the process, so the one thing the cap must not do is under-count
// after a crash and admit a subject straight past its bound.
//
// "Un-settled" is `NOT state IN (SETTLED, CANCELLED)`, expressed as the complement
// of the two terminal states rather than as a list of the seven live ones. The
// complement is the safe direction: a state added by a later ADR revision is
// counted as exposure by default, which over-counts (refusing a little traffic)
// rather than under-counting (admitting past the bound). A positive list would
// silently stop counting the new state.
//
// It counts only CREDIT_AUTHORIZED attempts, because they are the only ones that
// hold money: a SHADOW or FREE_STATUS_APPROVED attempt has no authorization and
// no authorized_amount (AT-3), so including them would make an org's shadow
// traffic consume a cap that exists to bound real holds.
func (r *PostgresRepository) Outstanding(ctx context.Context, billingSubjectID string) (billingadmission.Exposure, error) {
	if billingSubjectID == "" {
		return billingadmission.Exposure{}, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"cannot read outstanding exposure for an empty billing subject",
			nil,
			"f0a4c917-6d3b-4c58-9b1a-2e7f5c0d9a44")
	}

	var row struct {
		Count      int64
		Authorized decimal.Decimal
	}
	err := r.conn(ctx).
		Model(&dbschema.BillingAttempt{}).
		// COALESCE, because SUM over zero rows is NULL and a NULL scanned into a
		// decimal is a decoding error rather than a zero — which would surface as
		// "exposure unknown" for every subject with no attempts, i.e. for every
		// subject's first request.
		Select("COUNT(*) AS count, COALESCE(SUM(authorized_amount), 0) AS authorized").
		Where("billing_subject_id = ?", billingSubjectID).
		Where("admission_kind = ?", string(billingcontract.AdmissionCreditAuthorized)).
		Where("state NOT IN (?, ?)",
			string(billingcontract.AttemptSettled), string(billingcontract.AttemptCancelled)).
		Scan(&row).Error
	if err != nil {
		return billingadmission.Exposure{}, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read outstanding billing exposure",
			err,
			"3c1e8b6a-95d7-4f02-8a4c-6b0d17e9f235")
	}
	return billingadmission.Exposure{Count: row.Count, Authorized: row.Authorized}, nil
}
