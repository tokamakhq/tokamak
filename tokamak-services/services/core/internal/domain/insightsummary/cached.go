package insightsummary

import (
	"context"
	"strings"
	"time"

	"tokamak/core/internal/domain/tokenusage"
)

func (s *Service) CachedDigest(ctx context.Context, req DigestRequest) (*Digest, error) {
	if !s.Enabled() {
		return nil, ErrUnavailable
	}
	if req.OrganizationID == 0 || (req.ScopeKind != ScopeOrg && req.ScopeKind != ScopeMember && req.ScopeKind != ScopeTeam) || (req.ScopeKind != ScopeOrg && req.ScopeID == 0) || (req.ScopeKind == ScopeOrg && req.ScopeID != 0) {
		return nil, ErrScope
	}
	now := s.now()
	req.Regenerate = false
	req.TZOffsetMinutes = max(-MaxTZOffsetMinutes, min(MaxTZOffsetMinutes, req.TZOffsetMinutes))
	if req.End.After(now) {
		req.End = now
	}
	if !req.End.After(req.Start) {
		return nil, ErrWindow
	}
	shift := tzShift(req.TZOffsetMinutes)
	req.Start = localDayStart(req.Start, shift)
	req.End = localDayStart(req.End, shift).Add(24 * time.Hour)
	if req.End.Sub(req.Start) > MaxWindow+24*time.Hour {
		return nil, ErrWindow
	}
	sessions, err := s.store.SessionsForDigest(ctx, req)
	if err != nil {
		return nil, err
	}
	out := &Digest{OrganizationID: req.OrganizationID, ScopeKind: req.ScopeKind, ScopeID: req.ScopeID, Period: tokenusage.Period{StartDate: req.Start, EndDate: req.End}, TZOffsetMinutes: req.TZOffsetMinutes, Highlights: []Highlight{}, Themes: []Theme{}, Warnings: append([]string{}, Warnings...)}
	for _, session := range sessions {
		out.Sessions++
		out.Prompts += session.Prompts
		if strings.TrimSpace(session.Summary) != "" {
			out.SummarisedSessions++
		}
	}
	out.ByDay = dayFacts(req, sessions)
	dates := make([]string, 0, len(out.ByDay))
	for _, day := range out.ByDay {
		dates = append(dates, day.Date)
	}
	days, err := s.store.GetDayDigests(ctx, req, dates)
	if err != nil {
		return nil, err
	}
	byDay := sessionsByDay(req, sessions)
	for index := range out.ByDay {
		day := &out.ByDay[index]
		cached := days[day.Date]
		if cached == nil {
			if day.SummarisedSessions > 0 {
				day.Status = DayPending
				out.Stale = true
			}
			continue
		}
		final := dayFinal(day.Date, req.TZOffsetMinutes, now)
		status := DayLive
		if final {
			status = DayFinal
		}
		if dayStale(cached, day, byDay[day.Date], final, false, now) {
			out.Stale = true
		}
		applyDay(day, cached, status)
	}
	out.SourceFingerprint = dayFingerprint(out.ByDay)
	cached, err := s.store.GetDigest(ctx, req)
	if err != nil {
		return nil, err
	}
	if cached == nil {
		out.Stale = true
		out.Warnings = append(out.Warnings, "cached_digest_pending: no period text has been generated for this window; this read does not generate it")
	} else {
		usePeriod(out, cached)
		out.Stale = out.Stale || cached.SourceFingerprint != out.SourceFingerprint
	}
	out.Warnings = append(out.Warnings, "cached_only: generated text may lag the current counters")
	return out, nil
}
