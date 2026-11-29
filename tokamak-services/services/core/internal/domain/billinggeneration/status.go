package billinggeneration

import "tokamak/contract/billingcontract"

// DeriveStatus is the one place a generation's billing state is decided.
//
// It is a pure function on the three facts that decide it, so the repository,
// the handler and any future reader cannot disagree — and so the rule is
// readable in one screen instead of spread across a SQL CASE expression.
//
// The order of the branches is the argument:
//
//  1. NO ATTEMPT AT ALL means billing never admitted this request — the mode is
//     DISABLED process-wide, or the org is not enrolled. It is not billed, and no
//     later process will make it so.
//  2. CANCELLED is checked BEFORE the resolution, because AT-8 makes it a
//     STRUCTURAL claim that no provider was ever contacted. Reporting it as
//     "not billed" would be true but would lose the distinction that matters:
//     there is no generation here to report usage for.
//  3. ADMISSION KIND decides billability before any settlement exists (AT-1 makes
//     it orthogonal to lifecycle and AT-2 makes it immutable), so a SHADOW or
//     FREE_STATUS_APPROVED attempt answers `not_billed` whether or not its
//     observation has been written. The answer cannot change, and making a caller
//     poll for a zero we already know is a pointless round trip.
//  4. Only then does the resolution decide between `final` and `pending`. A
//     CAPTURE and a RELEASE are both FINAL — a release is a decided charge of
//     zero, which is a different sentence from "this is not billable".
func DeriveStatus(hasAttempt bool, attemptState, admissionKind string, hasResolution bool) Status {
	if !hasAttempt {
		return StatusNotBilled
	}
	if attemptState == string(billingcontract.AttemptCancelled) {
		return StatusCancelled
	}
	if admissionKind != string(billingcontract.AdmissionCreditAuthorized) {
		return StatusNotBilled
	}
	if hasResolution {
		return StatusFinal
	}
	return StatusPending
}
