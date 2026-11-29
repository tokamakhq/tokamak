package insightsummary

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/tokenusage"
)

// Service is the summariser. It is safe to construct without a Generator:
// every read then answers ErrUnavailable and the job does nothing, so a
// deployment without a configured model keeps Insights exactly as it was.
type Service struct {
	store     Store
	generator Generator
	now       func() time.Time
	log       zerolog.Logger
	// pendingBatch bounds one sweep; slots also bound overlapping sweeps and
	// direct session generation through this service instance.
	pendingBatch int
	sessionSlots chan struct{}
	claimLease   time.Duration
	renewTicks   func(time.Duration) (<-chan time.Time, func())
}

func NewService(store Store, generator Generator, log zerolog.Logger) *Service {
	return &Service{store: store, generator: generator, now: time.Now, log: log.With().Str("component", "insights-summary").Logger(),
		pendingBatch: MaxPendingBatch, sessionSlots: make(chan struct{}, SessionGenerationConcurrency), claimLease: SessionClaimLease,
		renewTicks: func(d time.Duration) (<-chan time.Time, func()) {
			ticker := time.NewTicker(d)
			return ticker.C, ticker.Stop
		}}
}

// Enabled reports whether a generator is constructed at all. It says nothing
// about any one organization: see EnabledFor.
func (s *Service) Enabled() bool { return s != nil && s.generator != nil }

// EnabledFor reports whether this organization's summaries can be generated:
// a generator exists and it has a model for the organization (the internal
// model chosen for it in the console, or a deployment default).
func (s *Service) EnabledFor(ctx context.Context, organizationID uint) bool {
	return s.Enabled() && s.generator.Available(ctx, organizationID)
}

// SessionSummary reads one generated summary inside the organization.
func (s *Service) SessionSummary(ctx context.Context, organizationID uint, sessionID string) (*SessionSummary, error) {
	if !s.Enabled() {
		return nil, ErrUnavailable
	}
	out, err := s.store.GetSessionSummary(ctx, organizationID, sessionID)
	if err != nil {
		return nil, err
	}
	if out == nil {
		waiting, err := s.store.PromptsWaiting(ctx, organizationID, sessionID)
		if err == nil && !waiting {
			return nil, ErrNoPrompts
		}
		return nil, ErrNotFound
	}
	if out.Themes == nil {
		out.Themes = []string{}
	}
	if out.Requests == nil {
		out.Requests = []RequestSummary{}
	}
	out.Warnings = Warnings
	return out, nil
}

// Digest answers the narrative for a scope and window. It is built in two
// layers so that a day which has ended is paid for once, whichever windows
// later cover it:
//
//  1. Day texts — a headline, bullets and themes per local calendar day, cached
//     in insights_day_digests (see fillDays for when one is regenerated). The
//     counters beside each day are recomputed from the sessions on every read,
//     so they are current even when the text is not.
//  2. The period text — headline, highlights and themes — written from the day
//     texts, not from every session, and cached per scope, window and time
//     zone together with the fingerprint of the day texts it read.
//
// A failed generation never takes away text already written: the cached
// version is served and the digest is marked Stale. Only when nothing was ever
// written does the digest carry an Error, and it still carries every counter.
func (s *Service) Digest(ctx context.Context, req DigestRequest) (*Digest, error) {
	if !s.Enabled() {
		return nil, ErrUnavailable
	}
	switch req.ScopeKind {
	case ScopeOrg, ScopeMember, ScopeTeam:
	default:
		return nil, ErrScope
	}
	req.TZOffsetMinutes = max(-MaxTZOffsetMinutes, min(MaxTZOffsetMinutes, req.TZOffsetMinutes))
	now := s.now()
	if req.End.After(now) {
		req.End = now
	}
	if !req.End.After(req.Start) {
		return nil, ErrWindow
	}
	// The window is widened to the reader's day edges: the cache key, the
	// session query and the day lines then all agree on what "Thursday" is.
	// The bound is checked on the EXPANDED window, with one day of slack for
	// the expansion, so a 92-day request from mid-day is still answered.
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
	d := &Digest{OrganizationID: req.OrganizationID, ScopeKind: req.ScopeKind, ScopeID: req.ScopeID,
		Period: tokenusage.Period{StartDate: req.Start, EndDate: req.End}, TZOffsetMinutes: req.TZOffsetMinutes,
		Highlights: []Highlight{}, Themes: []Theme{}, GeneratedAt: now, Fresh: true, Warnings: Warnings}
	summarised := make([]SessionForDigest, 0, len(sessions))
	for _, sess := range sessions {
		d.Sessions++
		d.Prompts += sess.Prompts
		if strings.TrimSpace(sess.Summary) != "" {
			summarised = append(summarised, sess)
		}
	}
	d.SummarisedSessions = int64(len(summarised))
	d.ByDay = dayFacts(req, sessions)
	if len(summarised) == 0 {
		return d, nil
	}
	if err := s.fillDays(ctx, req, d, sessions, now); err != nil {
		return nil, err
	}
	d.SourceFingerprint = dayFingerprint(d.ByDay)

	cached, err := s.store.GetDigest(ctx, req)
	if err != nil {
		return nil, err
	}
	if cached != nil && !req.Regenerate && !periodStale(cached, d.SourceFingerprint, now) {
		usePeriod(d, cached)
		d.Fresh = false
		return d, nil
	}
	if !hasDayText(d.ByDay) {
		// Every day with summaries is pending or failed: there is nothing to
		// write the period from yet. Keep what was written before, if anything.
		d.Fresh = false
		if cached != nil {
			usePeriod(d, cached)
			d.Stale = true
		} else if d.Stale {
			d.Error = "The digest could not be generated right now; the counters below are current."
		}
		return d, nil
	}
	raw, model, err := s.generator.Complete(ctx, req.OrganizationID, periodSystemPrompt, buildPeriodPrompt(req, d))
	var parsed *periodOutput
	if err == nil {
		parsed, err = parsePeriodOutput(raw)
	}
	if err != nil {
		if errors.Is(err, ErrNoModel) {
			return nil, err
		}
		s.log.Warn().Err(err).Uint("organization", req.OrganizationID).Str("scope", string(req.ScopeKind)).Msg("period digest failed; serving what is cached")
		d.Fresh, d.Stale = false, true
		if cached != nil {
			usePeriod(d, cached)
		} else {
			d.Error = "The period summary could not be generated right now; the days below are current."
		}
		return d, nil
	}
	d.Model = model
	d.Headline = clip(strings.TrimSpace(parsed.Headline), 1000)
	d.Summary = d.Headline
	d.Highlights = normaliseHighlights(parsed.Highlights, d.ByDay)
	d.Themes = countThemes(summarised, parsed.Themes)
	if err := s.store.PutDigest(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

// fillDays puts the cached or freshly generated text on every day line that
// has summarised sessions. A day's text is regenerated when:
//
//   - it has no text yet (subject to MaxDayGenerations);
//   - the day is FINAL — ended more than DaySettle ago — and one of its
//     sessions was newly summarised since the text was written. Nothing else
//     regenerates a final day: not a regenerate request, not a re-folded
//     summary. What a past day did does not change, so re-reading it must
//     not cost a model call;
//   - the day is LIVE (today, or still settling) and: a regenerate request
//     asked; or its summarised count moved and the text is DayMinAge old; or
//     a summary was rewritten after it and the text is DigestStaleAfter old.
//
// Generation runs newest day first, DayGenerationConcurrency at a time, at
// most MaxDayGenerations per read. A day past that bound keeps its older text
// if it has one and is otherwise answered as pending. The only error returned
// is ErrNoModel: every other failure leaves the day on its cached text.
func (s *Service) fillDays(ctx context.Context, req DigestRequest, d *Digest, sessions []SessionForDigest, now time.Time) error {
	dates := make([]string, 0, len(d.ByDay))
	for _, l := range d.ByDay {
		if l.SummarisedSessions > 0 {
			dates = append(dates, l.Date)
		}
	}
	cached, err := s.store.GetDayDigests(ctx, req, dates)
	if err != nil {
		s.log.Warn().Err(err).Msg("reading cached day digests failed; regenerating")
		cached = map[string]*DayDigest{}
	}
	byDate := sessionsByDay(req, sessions)
	status := func(date string) DayStatus {
		if dayFinal(date, req.TZOffsetMinutes, now) {
			return DayFinal
		}
		return DayLive
	}
	var todo []int
	for i := range d.ByDay {
		line := &d.ByDay[i]
		if line.SummarisedSessions == 0 {
			continue
		}
		c := cached[line.Date]
		if c != nil && !dayStale(c, line, byDate[line.Date], status(line.Date) == DayFinal, req.Regenerate, now) {
			applyDay(line, c, status(line.Date))
			continue
		}
		if len(todo) >= MaxDayGenerations {
			if c != nil {
				applyDay(line, c, status(line.Date))
			} else {
				line.Status = DayPending
			}
			continue
		}
		todo = append(todo, i)
	}
	if len(todo) == 0 {
		return nil
	}
	var noModel error
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, DayGenerationConcurrency)
	for _, i := range todo {
		line := &d.ByDay[i]
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			dd, err := s.generateDay(ctx, req, line, byDate[line.Date], now)
			if errors.Is(err, ErrNoModel) {
				mu.Lock()
				noModel = err
				mu.Unlock()
				return
			}
			if err != nil {
				s.log.Warn().Err(err).Str("day", line.Date).Uint("organization", req.OrganizationID).Msg("day digest failed; serving what is cached")
				mu.Lock()
				d.Stale = true
				mu.Unlock()
				if c := cached[line.Date]; c != nil {
					applyDay(line, c, status(line.Date))
				} else {
					line.Status = DayFailed
				}
				return
			}
			applyDay(line, dd, status(line.Date))
		}()
	}
	wg.Wait()
	return noModel
}

// dayFinal: the local day ended more than DaySettle ago.
func dayFinal(date string, offsetMinutes int, now time.Time) bool {
	dayEnd := localDate(date).Add(24*time.Hour - tzShift(offsetMinutes))
	return !now.Before(dayEnd.Add(DaySettle))
}

func dayStale(c *DayDigest, line *DayLine, day []SessionForDigest, final, regenerate bool, now time.Time) bool {
	age := now.Sub(c.GeneratedAt)
	if final {
		return c.SummarisedSessions != line.SummarisedSessions && age >= DigestMinAge
	}
	if regenerate {
		return true
	}
	if c.SummarisedSessions != line.SummarisedSessions {
		return age >= DayMinAge
	}
	newest := time.Time{}
	for _, s := range day {
		if strings.TrimSpace(s.Summary) != "" && s.GeneratedAt.After(newest) {
			newest = s.GeneratedAt
		}
	}
	return newest.After(c.GeneratedAt) && age >= DigestStaleAfter
}

func (s *Service) generateDay(ctx context.Context, req DigestRequest, line *DayLine, day []SessionForDigest, now time.Time) (*DayDigest, error) {
	summarised := make([]SessionForDigest, 0, len(day))
	for _, sess := range day {
		if strings.TrimSpace(sess.Summary) != "" {
			summarised = append(summarised, sess)
		}
	}
	if len(summarised) > MaxDaySessions {
		sort.SliceStable(summarised, func(i, j int) bool { return summarised[i].Prompts > summarised[j].Prompts })
		summarised = summarised[:MaxDaySessions]
		sort.SliceStable(summarised, func(i, j int) bool { return summarised[i].StartedAt.Before(summarised[j].StartedAt) })
	}
	raw, model, err := s.generator.Complete(ctx, req.OrganizationID, daySystemPrompt, buildDayPrompt(req, line, summarised))
	if err != nil {
		return nil, fmt.Errorf("day digest generation: %w", err)
	}
	parsed, err := parseDayOutput(raw)
	if err != nil {
		return nil, fmt.Errorf("day digest parse: %w", err)
	}
	dd := &DayDigest{OrganizationID: req.OrganizationID, ScopeKind: req.ScopeKind, ScopeID: req.ScopeID, TZOffsetMinutes: req.TZOffsetMinutes,
		Day: line.Date, Headline: clip(strings.TrimSpace(parsed.Headline), 1000), Bullets: normaliseBullets(parsed.Bullets),
		Themes: normaliseThemes(parsed.Themes, 4), Sessions: line.Sessions, SummarisedSessions: line.SummarisedSessions, Model: model, GeneratedAt: now}
	if err := s.store.PutDayDigest(ctx, dd); err != nil {
		return nil, err
	}
	return dd, nil
}

func applyDay(line *DayLine, dd *DayDigest, status DayStatus) {
	line.Headline, line.Summary = dd.Headline, dd.Headline
	line.Bullets, line.Themes = nonNil(dd.Bullets), nonNil(dd.Themes)
	line.Model = dd.Model
	at := dd.GeneratedAt
	line.GeneratedAt = &at
	line.Status = status
}

func hasDayText(days []DayLine) bool {
	for _, l := range days {
		if l.Headline != "" {
			return true
		}
	}
	return false
}

// periodStale: a cached period text holds while the day texts it was written
// from are the ones on the page. DigestMinAge still bounds a burst of reads.
func periodStale(cached *Digest, fingerprint string, now time.Time) bool {
	if now.Sub(cached.GeneratedAt) < DigestMinAge {
		return false
	}
	return cached.SourceFingerprint != fingerprint
}

// usePeriod copies the generated period fields of a cached digest onto the
// live one; counters and day lines stay live.
func usePeriod(d, cached *Digest) {
	d.Headline, d.Summary, d.Model, d.GeneratedAt = cached.Headline, cached.Summary, cached.Model, cached.GeneratedAt
	d.Highlights = cached.Highlights
	if d.Highlights == nil {
		d.Highlights = []Highlight{}
	}
	if d.Headline == "" {
		// A digest written before highlights existed carries its paragraph.
		d.Headline = cached.Summary
	}
	if len(cached.Themes) > 0 {
		d.Themes = cached.Themes
	}
}

// dayFingerprint names the day texts a period text is written from. Times
// are taken at microseconds, the precision the database keeps: a day text
// read back must fingerprint the same as when it was written.
func dayFingerprint(days []DayLine) string {
	h := sha256.New()
	for _, l := range days {
		if l.GeneratedAt != nil {
			fmt.Fprintf(h, "%s|%d;", l.Date, l.GeneratedAt.UnixMicro())
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func tzShift(offsetMinutes int) time.Duration { return time.Duration(offsetMinutes) * time.Minute }

// localDayStart is the UTC instant at which t's local day (at shift) began.
func localDayStart(t time.Time, shift time.Duration) time.Time {
	return t.UTC().Add(shift).Truncate(24 * time.Hour).Add(-shift)
}

func localDate(date string) time.Time {
	t, _ := time.Parse("2006-01-02", date)
	return t
}

// sessionDay is the reader's local date a session counts toward: the day it
// started, or the window's first day for a session that started before the
// window and ran into it.
func sessionDay(req DigestRequest, s SessionForDigest) string {
	at := s.StartedAt
	if at.Before(req.Start) {
		at = req.Start
	}
	return at.UTC().Add(tzShift(req.TZOffsetMinutes)).Format("2006-01-02")
}

func sessionsByDay(req DigestRequest, sessions []SessionForDigest) map[string][]SessionForDigest {
	out := map[string][]SessionForDigest{}
	for _, s := range sessions {
		day := sessionDay(req, s)
		out[day] = append(out[day], s)
	}
	return out
}

// dayFacts builds one line per local day with sessions, newest first, with
// every counter the page shows beside the day's text.
func dayFacts(req DigestRequest, sessions []SessionForDigest) []DayLine {
	type person struct {
		DayPerson
		id uint
	}
	byDate := map[string]*DayLine{}
	people := map[string]map[uint]*person{}
	teams := map[string]map[string]int64{}
	for _, s := range sessions {
		date := sessionDay(req, s)
		d := byDate[date]
		if d == nil {
			d = &DayLine{Date: date, Bullets: []string{}, Themes: []string{}, TopPeople: []DayPerson{}, Teams: []string{}}
			byDate[date] = d
			people[date] = map[uint]*person{}
			teams[date] = map[string]int64{}
		}
		d.Sessions++
		if strings.TrimSpace(s.Summary) != "" {
			d.SummarisedSessions++
		}
		d.Prompts += s.Prompts
		d.Commits += s.Commits
		d.PullRequests += s.PullRequests
		d.LinesAdded += s.LinesAdded
		d.LinesRemoved += s.LinesRemoved
		d.ActiveSeconds += s.ActiveSeconds
		p := people[date][s.UserID]
		if p == nil {
			p = &person{DayPerson: DayPerson{Name: or(s.UserName, "unknown"), Team: s.TeamName}, id: s.UserID}
			people[date][s.UserID] = p
		}
		p.Sessions++
		p.ActiveSeconds += s.ActiveSeconds
		if s.TeamName != "" {
			teams[date][s.TeamName]++
		}
	}
	out := make([]DayLine, 0, len(byDate))
	for date, d := range byDate {
		d.People = int64(len(people[date]))
		ranked := make([]*person, 0, len(people[date]))
		for _, p := range people[date] {
			ranked = append(ranked, p)
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].ActiveSeconds != ranked[j].ActiveSeconds {
				return ranked[i].ActiveSeconds > ranked[j].ActiveSeconds
			}
			if ranked[i].Sessions != ranked[j].Sessions {
				return ranked[i].Sessions > ranked[j].Sessions
			}
			return ranked[i].id < ranked[j].id
		})
		for _, p := range ranked[:min(3, len(ranked))] {
			d.TopPeople = append(d.TopPeople, p.DayPerson)
		}
		names := make([]string, 0, len(teams[date]))
		for t := range teams[date] {
			names = append(names, t)
		}
		sort.Slice(names, func(i, j int) bool {
			if teams[date][names[i]] != teams[date][names[j]] {
				return teams[date][names[i]] > teams[date][names[j]]
			}
			return names[i] < names[j]
		})
		d.Teams = names[:min(4, len(names))]
		d.Status = DayUnsummarised
		if d.SummarisedSessions > 0 {
			d.Status = DayPending
		}
		out = append(out, *d)
	}
	// Newest day first, the way a manager reads a week.
	sort.Slice(out, func(i, j int) bool { return out[i].Date > out[j].Date })
	return out
}

// SweepCaptures drops prompts older than the retention bound, summarised or
// not — a prompt that waited that long is not going to be summarised.
func (s *Service) SweepCaptures(ctx context.Context, retention time.Duration) (int64, error) {
	if retention <= 0 {
		retention = DefaultCaptureRetention
	}
	return s.store.SweepCaptures(ctx, s.now().Add(-retention))
}
