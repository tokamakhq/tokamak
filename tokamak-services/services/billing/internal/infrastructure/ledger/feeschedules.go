package ledger

// Fee schedules (plan D4, LG-27): the versioned, effective-dated pricing policy
// a deposit quotes against, plus the exact-rational parse that keeps the rate
// out of a float64.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// ─────────────────────────────────────────────────────────────────────────────
// Fee schedules
// ─────────────────────────────────────────────────────────────────────────────

// ActiveFeeSchedule returns the schedule covering `at`.
//
// `percentage_rate` is read as TEXT and parsed into an exact rational, never
// scanned into a float64. numeric(9,6) renders as a fixed six-digit decimal, so
// "0.055000" becomes 55000/1000000 exactly — whereas a float64 scan would make
// 0.055 an approximation and every fee derived from it off by a fraction of a
// cent that rounding sometimes turns into a whole one.
//
// The TIER (P2): a `personal` or `organization` schedule covering the instant is
// preferred over the `any` one, and `any` is the fallback rather than a second
// candidate — `launch-usd-v1` keeps pricing every subject until finance inserts
// a tier row. Two tiers never compete: the query admits exactly the caller's
// tier and `any`, and orders the tier first.
func (s *Store) ActiveFeeSchedule(ctx context.Context, currency string, at time.Time, isPersonal bool) (billing.FeeSchedule, error) {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if len(cur) != 3 {
		return billing.FeeSchedule{}, billing.ErrInvalidRequest("currency must be a 3-letter ISO-4217 code")
	}
	tier := "organization"
	if isPersonal {
		tier = "personal"
	}
	var (
		sc      billing.FeeSchedule
		rateTxt string
		scale   int16
		mode    string
	)
	err := s.pool.QueryRow(ctx, `
SELECT fee_schedule_id, version, currency, applies_to, effective_from, effective_to,
       percentage_rate::text, min_fee_minor, min_principal_minor, max_principal_minor,
       minor_unit_scale, rounding_mode, collects_tax
FROM fee_schedules
WHERE currency = $1
  AND applies_to IN ('any', $3)
  AND effective_from <= $2
  AND (effective_to IS NULL OR effective_to > $2)
-- The tier row first, then the fallback. Within a tier, ORDER BY version DESC is
-- a belt-and-braces tiebreak: the partial unique index already makes at most one
-- OPEN schedule per (currency, tier), and the exclusion constraint makes closed
-- ones non-overlapping. If a bad pair of rows ever did overlap, taking the newest
-- version is the deterministic answer — a query that could return either would
-- price two identical purchases differently.
ORDER BY (applies_to = $3) DESC, version DESC
LIMIT 1`, cur, at, tier).Scan(
		&sc.ID, &sc.Version, &sc.Currency, &sc.AppliesTo, &sc.EffectiveFrom, &sc.EffectiveTo,
		&rateTxt, &sc.MinFeeMinor, &sc.MinPrincipalMinor, &sc.MaxPrincipalMinor,
		&scale, &mode, &sc.CollectsTax)
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.FeeSchedule{}, &billing.ProtocolError{
			Code: billing.CodeNoFeeSchedule, Status: http.StatusServiceUnavailable,
			Message:   "no fee schedule is effective for " + cur + "; purchases are refused rather than priced against a default",
			Rule:      "D4",
			Alert:     billingcontract.AlertPage,
			Retryable: true,
		}
	}
	if err != nil {
		return billing.FeeSchedule{}, billing.ErrInternal("read fee schedule", err)
	}
	sc.MinorUnitScale = int(scale)
	sc.RoundingMode = money.RoundingMode(mode)
	num, den, perr := parseDecimalRational(rateTxt)
	if perr != nil {
		return billing.FeeSchedule{}, billing.ErrInternal(
			"fee schedule "+sc.ID+" has an unparseable rate "+rateTxt, perr)
	}
	sc.RateNumerator, sc.RateDenominator = num, den
	if verr := sc.Validate(); verr != nil {
		return billing.FeeSchedule{}, verr
	}
	return sc, nil
}

// parseDecimalRational turns a plain decimal string into an exact rational.
//
// "0.055000" → (55000, 1000000). No float ever appears. The denominator is
// 10^(fraction digits), which for numeric(9,6) is at most 1e6 — comfortably
// inside int64 and inside the mulDiv headroom the fee computation needs.
func parseDecimalRational(s string) (num, den int64, err error) {
	s = strings.TrimSpace(s)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	if intPart == "" && fracPart == "" {
		return 0, 0, errors.New("empty decimal")
	}
	// The numerator is every digit with the point removed; the denominator is
	// 10^(fraction digits). "0.055000" therefore becomes 55000 / 1000000.
	den = 1
	var acc int64
	for _, digits := range []string{intPart, fracPart} {
		for i := 0; i < len(digits); i++ {
			c := digits[i]
			if c < '0' || c > '9' {
				return 0, 0, errors.New("not a decimal: " + s)
			}
			// 1e17 bounds the accumulator well inside int64 while covering every
			// rate a numeric(9,6) column can hold, and the check runs BEFORE the
			// multiply so it cannot overflow on the way to detecting overflow.
			if acc > 1e17 {
				return 0, 0, errors.New("decimal out of range: " + s)
			}
			acc = acc*10 + int64(c-'0')
		}
	}
	// AND AFTER THE LAST DIGIT, which the pre-multiply check cannot see: a value
	// that crossed the bound on its final digit left the loop with an accumulator
	// the check never examined.
	if acc > 1e17 {
		return 0, 0, errors.New("decimal out of range: " + s)
	}
	for i := 0; i < len(fracPart); i++ {
		if den > 1e17 {
			return 0, 0, errors.New("decimal has too many fraction digits: " + s)
		}
		den *= 10
	}
	if neg {
		acc = -acc
	}
	return acc, den, nil
}
