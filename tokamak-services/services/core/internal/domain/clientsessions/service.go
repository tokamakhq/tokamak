package clientsessions

import (
	"context"
	"sort"
	"strings"
	"time"

	"tokamak/core/internal/domain/tokenusage"
)

// Repository is the read side over client_sessions / client_telemetry_events
// and the read-only attribution join on token_usage. Every method narrows by
// the AnalyticsScope the handler resolved; none widens it.
type Repository interface {
	MemberPage(context.Context, tokenusage.AnalyticsQuery, ListOptions, time.Time) ([]ActivityMember, bool, error)
	// Summary counts sessions, prompts and members with telemetry in scope.
	Summary(ctx context.Context, q tokenusage.AnalyticsQuery, now time.Time) (*Summary, error)
	// List pages sessions in scope, newest activity first unless sorted otherwise.
	List(ctx context.Context, q tokenusage.AnalyticsQuery, opts ListOptions, now time.Time) ([]Session, int64, error)
	// Get returns one session by row id, only when it lies inside scope.
	Get(ctx context.Context, scope tokenusage.AnalyticsScope, id string, now time.Time) (*Session, error)
	// Timeline returns the per-minute buckets of one session's events.
	Timeline(ctx context.Context, session *Session) ([]TimelineBucket, error)
	// Heatmap answers one grain; member rows carry only members with telemetry.
	Heatmap(ctx context.Context, q tokenusage.AnalyticsQuery, grain Grain, tzOffsetMinutes int) (*Heatmap, error)
	// Attribute fills Attribution on the given sessions from token_usage.
	Attribute(ctx context.Context, sessions []Session) error
	// Totals is the comparable KPI subset over one window, attributed cost
	// included; the service asks twice (this window, the one before).
	Totals(ctx context.Context, q tokenusage.AnalyticsQuery) (*SummaryTotals, *ReportedTokens, error)
	// Members is one row per member with telemetry in scope, sparkline
	// included; previous-window active time is filled from a second call.
	Members(ctx context.Context, q tokenusage.AnalyticsQuery, tzOffsetMinutes int, now time.Time) ([]MemberStats, error)
	// MemberActiveSeconds is active time per member over a window (the
	// previous-period figure on a People row).
	MemberActiveSeconds(ctx context.Context, q tokenusage.AnalyticsQuery) (map[uint]float64, error)
	// Series is active time, sessions and prompts per local day.
	Series(ctx context.Context, q tokenusage.AnalyticsQuery, tzOffsetMinutes int) ([]SeriesPoint, error)
	// Insights answers the Advanced-depth breakdowns from the projection and
	// the event table.
	Insights(ctx context.Context, q tokenusage.AnalyticsQuery) (*Insights, error)
}

// Service applies the read rules: bounded windows, the grain vocabulary, the
// roster merge that turns "no rows" into "no telemetry", and the shares the
// heat map is painted with.
type Service struct {
	repo Repository
	now  func() time.Time
}

func NewService(repo Repository) *Service { return &Service{repo: repo, now: time.Now} }

// ValidateQuery clamps a future end to now and refuses a window the retained
// data cannot answer. Provider and agent are usage-fact filters; telemetry has
// neither, so a query carrying one is a 400 rather than a silently wrong
// number (R3).
func ValidateQuery(q tokenusage.AnalyticsQuery, now time.Time) (tokenusage.AnalyticsQuery, error) {
	if q.EndDate.After(now) {
		q.EndDate = now.UTC()
	}
	if !q.EndDate.After(q.StartDate) || q.EndDate.Sub(q.StartDate) > MaxWindow {
		return q, ErrWindow
	}
	if q.Scope.Provider != "" || q.Scope.AgentID != "" {
		return q, ErrFilter
	}
	return q, nil
}

func (s *Service) Summary(ctx context.Context, q tokenusage.AnalyticsQuery, roster Roster) (*Summary, error) {
	now := s.now()
	q, err := ValidateQuery(q, now)
	if err != nil {
		return nil, err
	}
	sum, err := s.repo.Summary(ctx, q, now)
	if err != nil {
		return nil, err
	}
	sum.Period = tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}
	sum.GeneratedAt = now
	if sum.ByClient == nil {
		sum.ByClient = []ClientCount{}
	}
	sum.MembersWithoutSession = []Member{}
	if roster != nil {
		n := int64(len(roster))
		sum.MembersInScope = &n
		if n > 0 {
			cov := float64(sum.MembersWithTelemetry) / float64(n)
			if cov > 1 {
				cov = 1
			}
			sum.TelemetryCoverage = &cov
		}
	}
	sum.Warnings = Warnings
	// The comparable totals, this window and the one before it. The previous
	// window is offered only when it lies inside the retained telemetry; a
	// delta against a partially retained window would understate the past.
	totals, tokens, err := s.repo.Totals(ctx, q)
	if err != nil {
		return nil, err
	}
	if totals != nil {
		sum.APIErrors = totals.APIErrors
		sum.ReportedCostUSD = totals.ReportedCostUSD
		sum.AttributedCostUSD = totals.AttributedCostUSD
	}
	if tokens != nil {
		sum.Tokens = *tokens
	}
	if prev, ok := previousWindow(q, now); ok {
		pt, _, err := s.repo.Totals(ctx, prev)
		if err != nil {
			return nil, err
		}
		sum.Previous = pt
	}
	return sum, nil
}

// previousWindow is the window of the same length ending where q starts,
// when that whole window is still inside the retained telemetry.
func previousWindow(q tokenusage.AnalyticsQuery, now time.Time) (tokenusage.AnalyticsQuery, bool) {
	span := q.EndDate.Sub(q.StartDate)
	prev := q
	prev.EndDate = q.StartDate
	prev.StartDate = q.StartDate.Add(-span)
	if prev.StartDate.Before(now.Add(-MaxWindow)) {
		return prev, false
	}
	return prev, true
}

// Members is the People table: every member with telemetry in scope, most
// active first unless sorted otherwise, each with a per-day sparkline and the
// previous window's active time for the change column.
func (s *Service) Members(ctx context.Context, q tokenusage.AnalyticsQuery, sortBy string, tzOffsetMinutes int) (*MembersPage, error) {
	now := s.now()
	q, err := ValidateQuery(q, now)
	if err != nil {
		return nil, err
	}
	if !MembersSort[sortBy] {
		sortBy = "active"
	}
	if tzOffsetMinutes < -14*60 || tzOffsetMinutes > 14*60 {
		tzOffsetMinutes = 0
	}
	rows, err := s.repo.Members(ctx, q, tzOffsetMinutes, now)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []MemberStats{}
	}
	if prev, ok := previousWindow(q, now); ok && len(rows) > 0 {
		before, err := s.repo.MemberActiveSeconds(ctx, prev)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rows[i].PreviousActiveSeconds = before[rows[i].UserID]
		}
	}
	days := localDays(q.StartDate, q.EndDate, tzOffsetMinutes)
	for i := range rows {
		rows[i].Live = now.Sub(rows[i].LastSeenAt) <= LiveWindow
		if rows[i].Models == nil {
			rows[i].Models = []string{}
		}
		rows[i].Daily = padDaily(rows[i].Daily, len(days))
	}
	sortMemberStats(rows, sortBy)
	return &MembersPage{Period: tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}, TZOffsetMinutes: tzOffsetMinutes, Members: rows, Sort: sortBy, Warnings: Warnings}, nil
}

func sortMemberStats(rows []MemberStats, sortBy string) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch sortBy {
		case "cost":
			if c := a.AttributedCostUSD.Cmp(b.AttributedCostUSD); c != 0 {
				return c > 0
			}
		case "prompts":
			if a.Prompts != b.Prompts {
				return a.Prompts > b.Prompts
			}
		case "last_seen":
			if !a.LastSeenAt.Equal(b.LastSeenAt) {
				return a.LastSeenAt.After(b.LastSeenAt)
			}
		case "errors":
			if a.APIErrors != b.APIErrors {
				return a.APIErrors > b.APIErrors
			}
		case "sessions":
			if a.Sessions != b.Sessions {
				return a.Sessions > b.Sessions
			}
		}
		if a.ActiveSeconds != b.ActiveSeconds {
			return a.ActiveSeconds > b.ActiveSeconds
		}
		return strings.ToLower(displayName(a.Member)) < strings.ToLower(displayName(b.Member))
	})
}

// Series is the daily trend of this window beside the previous one; both are
// zero-filled to the window's local days so the lines align point for point.
// The previous line is empty when that window falls outside retention.
func (s *Service) Series(ctx context.Context, q tokenusage.AnalyticsQuery, tzOffsetMinutes int) (*ActivitySeries, error) {
	now := s.now()
	q, err := ValidateQuery(q, now)
	if err != nil {
		return nil, err
	}
	if tzOffsetMinutes < -14*60 || tzOffsetMinutes > 14*60 {
		tzOffsetMinutes = 0
	}
	cur, err := s.repo.Series(ctx, q, tzOffsetMinutes)
	if err != nil {
		return nil, err
	}
	out := &ActivitySeries{Period: tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}, TZOffsetMinutes: tzOffsetMinutes, Warnings: Warnings}
	out.Current = fillSeries(cur, localDays(q.StartDate, q.EndDate, tzOffsetMinutes))
	prev, ok := previousWindow(q, now)
	out.PreviousPeriod = tokenusage.Period{StartDate: prev.StartDate, EndDate: prev.EndDate}
	out.Previous = []SeriesPoint{}
	if ok {
		pts, err := s.repo.Series(ctx, prev, tzOffsetMinutes)
		if err != nil {
			return nil, err
		}
		out.Previous = fillSeries(pts, localDays(prev.StartDate, prev.EndDate, tzOffsetMinutes))
	}
	return out, nil
}

// Insights answers the Advanced-depth breakdowns; the distributions are
// bucketed here so the edges live in one place (LengthBuckets, PromptBuckets).
func (s *Service) Insights(ctx context.Context, q tokenusage.AnalyticsQuery) (*Insights, error) {
	now := s.now()
	q, err := ValidateQuery(q, now)
	if err != nil {
		return nil, err
	}
	in, err := s.repo.Insights(ctx, q)
	if err != nil {
		return nil, err
	}
	if in == nil {
		in = &Insights{}
	}
	in.Period = tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}
	if in.ByTeam == nil {
		in.ByTeam = []TeamStat{}
	}
	if in.ByModel == nil {
		in.ByModel = []KeyCount{}
	}
	if in.ByTool == nil {
		in.ByTool = []KeyCount{}
	}
	if in.LengthDistribution == nil {
		in.LengthDistribution = emptyBuckets(lengthLabels())
	}
	if in.PromptsDistribution == nil {
		in.PromptsDistribution = emptyBuckets(promptLabels())
	}
	in.Warnings = Warnings
	return in, nil
}

// BucketLength and BucketPrompts place one session on the fixed edges; the
// repository counts with them so the SQL and the labels cannot drift apart.
func BucketLength(activeSeconds float64) string {
	for _, b := range LengthBuckets {
		if b.MaxSeconds == 0 || activeSeconds < b.MaxSeconds {
			return b.Label
		}
	}
	return LengthBuckets[len(LengthBuckets)-1].Label
}

func BucketPrompts(prompts int64) string {
	for _, b := range PromptBuckets {
		if b.Max == 0 || prompts < b.Max {
			return b.Label
		}
	}
	return PromptBuckets[len(PromptBuckets)-1].Label
}

func lengthLabels() []string {
	out := make([]string, 0, len(LengthBuckets))
	for _, b := range LengthBuckets {
		out = append(out, b.Label)
	}
	return out
}

func promptLabels() []string {
	out := make([]string, 0, len(PromptBuckets))
	for _, b := range PromptBuckets {
		out = append(out, b.Label)
	}
	return out
}

func emptyBuckets(labels []string) []Bucket {
	out := make([]Bucket, 0, len(labels))
	for _, l := range labels {
		out = append(out, Bucket{Label: l})
	}
	return out
}

// CompleteBuckets orders counted buckets on the fixed labels, zero-filling
// the empty ones, so a bar chart always has every bar.
func CompleteBuckets(counted map[string]int64, labels []string) []Bucket {
	out := make([]Bucket, 0, len(labels))
	for _, l := range labels {
		out = append(out, Bucket{Label: l, Sessions: counted[l]})
	}
	return out
}

// LengthLabels and PromptLabels expose the fixed orders to the repository.
func LengthLabels() []string { return lengthLabels() }
func PromptLabels() []string { return promptLabels() }

// localDays lists the local calendar days (YYYY-MM-DD) a window touches.
func localDays(start, end time.Time, tzOffsetMinutes int) []string {
	shift := time.Duration(tzOffsetMinutes) * time.Minute
	first := start.UTC().Add(shift).Truncate(24 * time.Hour)
	last := end.UTC().Add(shift).Add(-time.Nanosecond).Truncate(24 * time.Hour)
	out := []string{}
	for d := first; !d.After(last) && len(out) < 400; d = d.Add(24 * time.Hour) {
		out = append(out, d.Format("2006-01-02"))
	}
	return out
}

func fillSeries(points []SeriesPoint, days []string) []SeriesPoint {
	index := map[string]SeriesPoint{}
	for _, p := range points {
		index[p.Date] = p
	}
	out := make([]SeriesPoint, 0, len(days))
	for _, d := range days {
		p, ok := index[d]
		if !ok {
			p = SeriesPoint{Date: d}
		}
		out = append(out, p)
	}
	return out
}

func padDaily(daily []float64, n int) []float64 {
	if len(daily) == n {
		return daily
	}
	out := make([]float64, n)
	copy(out, daily)
	return out
}

// SummaryWithRoster is Summary plus the roster members who sent nothing,
// which needs the ids that DID send something. Repositories answer that
// through Heatmap(member_hour); the handler calls this variant when it has a
// roster so the coverage list is exact.
func (s *Service) SummaryWithRoster(ctx context.Context, q tokenusage.AnalyticsQuery, roster Roster, tzOffsetMinutes int) (*Summary, error) {
	sum, err := s.Summary(ctx, q, roster)
	if err != nil {
		return nil, err
	}
	if roster == nil {
		return sum, nil
	}
	q, _ = ValidateQuery(q, s.now())
	hm, err := s.repo.Heatmap(ctx, q, GrainMemberHour, tzOffsetMinutes)
	if err != nil {
		return nil, err
	}
	active := map[uint]bool{}
	for _, row := range hm.Members {
		active[row.UserID] = true
	}
	missing := make([]Member, 0)
	for _, m := range roster {
		if !active[m.UserID] {
			missing = append(missing, m)
		}
	}
	sortMembers(missing)
	sum.MembersWithoutSession = missing
	return sum, nil
}

func (s *Service) List(ctx context.Context, q tokenusage.AnalyticsQuery, opts ListOptions) (*Page, error) {
	now := s.now()
	q, err := ValidateQuery(q, now)
	if err != nil {
		return nil, err
	}
	if opts.Limit <= 0 {
		opts.Limit = DefaultListLimit
	}
	if opts.Limit > MaxListLimit {
		opts.Limit = MaxListLimit
	}
	if opts.Offset < 0 {
		opts.Offset = 0
	}
	switch opts.Sort {
	case "", "last_seen":
		opts.Sort = "last_seen"
	case "started", "prompts", "duration", "cost":
	default:
		opts.Sort = "last_seen"
	}
	sessions, total, err := s.repo.List(ctx, q, opts, now)
	if err != nil {
		return nil, err
	}
	if sessions == nil {
		sessions = []Session{}
	}
	if err := s.repo.Attribute(ctx, sessions); err != nil {
		return nil, err
	}
	for i := range sessions {
		finish(&sessions[i], now)
	}
	page := &Page{Period: tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}, Sessions: sessions, Total: total, Warnings: Warnings}
	if next := opts.Offset + len(sessions); int64(next) < total && len(sessions) == opts.Limit {
		page.NextOffset = &next
	}
	return page, nil
}

func (s *Service) Get(ctx context.Context, scope tokenusage.AnalyticsScope, id string) (*Session, error) {
	now := s.now()
	if scope.Provider != "" || scope.AgentID != "" {
		return nil, ErrFilter
	}
	if len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
		return nil, ErrNotFound
	}
	sess, err := s.repo.Get(ctx, scope, id, now)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, ErrNotFound
	}
	one := []Session{*sess}
	if err := s.repo.Attribute(ctx, one); err != nil {
		return nil, err
	}
	finish(&one[0], now)
	return &one[0], nil
}

func (s *Service) Timeline(ctx context.Context, scope tokenusage.AnalyticsScope, id string) (*Timeline, error) {
	sess, err := s.Get(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	buckets, err := s.repo.Timeline(ctx, sess)
	if err != nil {
		return nil, err
	}
	if buckets == nil {
		buckets = []TimelineBucket{}
	}
	return &Timeline{Session: *sess, Buckets: buckets, Warnings: Warnings}, nil
}

// Heatmap answers one grain. For member_hour a roster, when known, is merged
// in so members who sent nothing appear as rows flagged has_telemetry=false.
func (s *Service) Heatmap(ctx context.Context, q tokenusage.AnalyticsQuery, grain Grain, tzOffsetMinutes int, roster Roster) (*Heatmap, error) {
	now := s.now()
	q, err := ValidateQuery(q, now)
	if err != nil {
		return nil, err
	}
	switch grain {
	case GrainHourWeekday, GrainMemberHour, GrainDay:
	default:
		return nil, ErrGrain
	}
	if tzOffsetMinutes < -14*60 || tzOffsetMinutes > 14*60 {
		tzOffsetMinutes = 0
	}
	hm, err := s.repo.Heatmap(ctx, q, grain, tzOffsetMinutes)
	if err != nil {
		return nil, err
	}
	hm.Period = tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}
	hm.Grain = grain
	hm.TZOffsetMinutes = tzOffsetMinutes
	hm.Warnings = Warnings
	switch grain {
	case GrainHourWeekday:
		hm.Cells = completeGrid(hm.Cells)
	case GrainDay:
		hm.Cells = completeDays(hm.Cells, q.StartDate, q.EndDate, tzOffsetMinutes)
	case GrainMemberHour:
		hm.Cells = nil
		if hm.Members == nil {
			hm.Members = []MemberRow{}
		}
		for i := range hm.Members {
			hm.Members[i].Cells = completeHours(hm.Members[i].Cells)
			hm.Members[i].HasTelemetry = true
		}
		if roster != nil {
			present := map[uint]bool{}
			for _, row := range hm.Members {
				present[row.UserID] = true
			}
			for _, m := range roster {
				if !present[m.UserID] {
					hm.Members = append(hm.Members, MemberRow{Member: m, Cells: completeHours(nil)})
				}
			}
		}
		sort.SliceStable(hm.Members, func(i, j int) bool {
			a, b := hm.Members[i], hm.Members[j]
			if a.HasTelemetry != b.HasTelemetry {
				return a.HasTelemetry
			}
			if a.TotalActiveMinutes != b.TotalActiveMinutes {
				return a.TotalActiveMinutes > b.TotalActiveMinutes
			}
			return strings.ToLower(displayName(a.Member)) < strings.ToLower(displayName(b.Member))
		})
	}
	hm.MaxActive = 0
	for _, c := range hm.Cells {
		if c.ActiveMinutes > hm.MaxActive {
			hm.MaxActive = c.ActiveMinutes
		}
	}
	for _, row := range hm.Members {
		for _, c := range row.Cells {
			if c.ActiveMinutes > hm.MaxActive {
				hm.MaxActive = c.ActiveMinutes
			}
		}
	}
	paint := func(cells []Cell) {
		for i := range cells {
			if hm.MaxActive > 0 {
				cells[i].Share = float64(cells[i].ActiveMinutes) / float64(hm.MaxActive)
			}
		}
	}
	paint(hm.Cells)
	for i := range hm.Members {
		paint(hm.Members[i].Cells)
	}
	return hm, nil
}

// finish derives the display fields the row does not store.
func finish(s *Session, now time.Time) {
	s.Live = now.Sub(s.LastSeenAt) <= LiveWindow
	s.DurationSeconds = s.LastSeenAt.Sub(s.StartedAt).Seconds()
	if s.DurationSeconds < 0 {
		s.DurationSeconds = 0
	}
	if s.Models == nil {
		s.Models = []string{}
	}
	if s.Source == "" {
		s.Source = SourceOTel
	}
	if s.LinkQuality == "" {
		s.LinkQuality = LinkNone
	}
	if s.Attribution.Method == "" {
		s.Attribution.Method = s.LinkQuality
	}
}

func completeGrid(cells []Cell) []Cell {
	grid := make([]Cell, 0, 7*24)
	index := map[[2]int]Cell{}
	for _, c := range cells {
		index[[2]int{c.Weekday, c.Hour}] = c
	}
	for d := 0; d < 7; d++ {
		for h := 0; h < 24; h++ {
			c, ok := index[[2]int{d, h}]
			if !ok {
				c = Cell{Weekday: d, Hour: h}
			}
			grid = append(grid, c)
		}
	}
	return grid
}

func completeHours(cells []Cell) []Cell {
	out := make([]Cell, 24)
	for h := range out {
		out[h] = Cell{Hour: h}
	}
	for _, c := range cells {
		if c.Hour >= 0 && c.Hour < 24 {
			out[c.Hour] = c
		}
	}
	return out
}

// completeDays fills every local calendar day of the window so the calendar
// has a cell for a day with nothing in it.
func completeDays(cells []Cell, start, end time.Time, tzOffsetMinutes int) []Cell {
	shift := time.Duration(tzOffsetMinutes) * time.Minute
	index := map[string]Cell{}
	for _, c := range cells {
		index[c.Date] = c
	}
	first := start.UTC().Add(shift).Truncate(24 * time.Hour)
	last := end.UTC().Add(shift).Add(-time.Nanosecond).Truncate(24 * time.Hour)
	out := make([]Cell, 0, int(last.Sub(first).Hours()/24)+1)
	for d := first; !d.After(last); d = d.Add(24 * time.Hour) {
		key := d.Format("2006-01-02")
		c, ok := index[key]
		if !ok {
			c = Cell{Date: key}
		}
		out = append(out, c)
	}
	return out
}

func displayName(m Member) string {
	if m.Name != "" {
		return m.Name
	}
	return m.Email
}

func sortMembers(list []Member) {
	sort.SliceStable(list, func(i, j int) bool {
		return strings.ToLower(displayName(list[i])) < strings.ToLower(displayName(list[j]))
	})
}
