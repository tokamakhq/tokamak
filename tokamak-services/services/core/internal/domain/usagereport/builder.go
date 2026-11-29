package usagereport

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

// TopN is how many members and models the report lists before folding the
// rest into one "others" row; the CSV bundle carries every row.
const TopN = 10

// insightsFeature is organization.FeatureInsights; repeated here so the
// domain does not import the organization package for one string.
const insightsFeature = "insights"

// Builder assembles a snapshot from the organization's data.
type Builder struct {
	data        DataReader
	reliability ReliabilityReader
	routing     RoutingReader
	features    FeatureSource
}

// NewBuilder wires the readers. routing and features may be nil (no routing
// section; no sessions section).
func NewBuilder(data DataReader, reliability ReliabilityReader, routing RoutingReader, features FeatureSource) *Builder {
	return &Builder{data: data, reliability: reliability, routing: routing, features: features}
}

// Build reads one month and returns its snapshot.
func (b *Builder) Build(ctx context.Context, orgID uint, m Month, now time.Time, generatedBy string) (*Snapshot, error) {
	org, err := b.data.Organization(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("read organization: %w", err)
	}
	prevM := m.Previous()
	cur, err := b.data.Totals(ctx, orgID, m.Start(), m.End())
	if err != nil {
		return nil, fmt.Errorf("read totals: %w", err)
	}
	prev, err := b.data.Totals(ctx, orgID, prevM.Start(), prevM.End())
	if err != nil {
		return nil, fmt.Errorf("read previous totals: %w", err)
	}
	snap := &Snapshot{
		SchemaVersion: SchemaVersion,
		Organization:  OrgRef{ID: org.ID, PublicID: org.PublicID, Name: org.Name},
		Period:        periodOf(m),
		Previous:      periodOf(prevM),
		GeneratedAt:   now.UTC(),
		Partial:       !m.Settled(now),
		GeneratedBy:   generatedBy,
		Coverage: CoverageNote{
			PrevKeys:    prev.Requests == 0 || prev.KeyRows > 0,
			PrevTeams:   prev.Requests == 0 || prev.TeamRows > 0,
			PrevLatency: prev.Requests == 0 || prev.LatencyRows > 0,
		},
	}
	if err := b.daily(ctx, snap, orgID, m, prev); err != nil {
		return nil, err
	}
	if err := b.teams(ctx, snap, orgID, m, cur, prev); err != nil {
		return nil, err
	}
	b.summary(snap, org, m, prevM, cur, prev)
	if err := b.models(ctx, snap, orgID, m, cur); err != nil {
		return nil, err
	}
	if err := b.members(ctx, snap, orgID, m, cur); err != nil {
		return nil, err
	}
	if err := b.reliabilitySection(ctx, snap, orgID, m, cur, prev); err != nil {
		return nil, err
	}
	if err := b.routingSection(ctx, snap, orgID, m); err != nil {
		return nil, err
	}
	if err := b.sessionsSection(ctx, snap, orgID, m, cur); err != nil {
		return nil, err
	}
	snap.Brief = Brief(snap)
	return snap, nil
}

func (b *Builder) summary(snap *Snapshot, org OrgInfo, m, prevM Month, cur, prev Totals) {
	days := decimal.NewFromInt(int64(m.Days()))
	prevDays := decimal.NewFromInt(int64(prevM.Days()))
	s := Summary{
		CostUSD:           cur.CostUSD,
		PrevCostUSD:       prev.CostUSD,
		CostPerDayUSD:     cur.CostUSD.Div(days).Round(2),
		PrevCostPerDay:    prev.CostUSD.Div(prevDays).Round(2),
		Requests:          cur.Requests,
		PrevRequests:      prev.Requests,
		TotalTokens:       cur.TotalTokens,
		PrevTotalTokens:   prev.TotalTokens,
		InputTokens:       cur.InputTokens,
		OutputTokens:      cur.OutputTokens,
		CacheReadTokens:   cur.CacheReadTokens,
		CacheWriteTokens:  cur.CacheWriteTokens,
		ActiveMembers:     cur.ActiveMembers,
		PrevActiveMembers: prev.ActiveMembers,
		RosterMembers:     org.Members,
		ActiveAgents:      cur.ActiveAgents,
		ActiveKeys:        cur.ActiveKeys,
		ModelIDs:          cur.ModelIDs,
		PrevModelIDs:      prev.ModelIDs,
		CostChange:        decChange(cur.CostUSD, prev.CostUSD),
		CostPerDayChange:  decChange(cur.CostUSD.Div(days), prev.CostUSD.Div(prevDays)),
		RequestsChange:    change(float64(cur.Requests), float64(prev.Requests)),
		TokensChange:      change(float64(cur.TotalTokens), float64(prev.TotalTokens)),
		NoTeamCostUSD:     decimal.Zero,
	}
	if snap.Coverage.PrevKeys {
		k := prev.ActiveKeys
		s.PrevActiveKeys = &k
	}
	if snap.Teams.NoTeam != nil {
		s.NoTeamCostUSD = snap.Teams.NoTeam.CostUSD
	}
	var busiest *DailyPoint
	for i := range snap.Daily.Points {
		p := snap.Daily.Points[i]
		if busiest == nil || p.CostUSD.GreaterThan(busiest.CostUSD) {
			busiest = &p
		}
	}
	if busiest != nil && busiest.CostUSD.IsPositive() {
		s.BusiestDay = busiest
	}
	snap.Summary = s
}

func (b *Builder) daily(ctx context.Context, snap *Snapshot, orgID uint, m Month, prev Totals) error {
	rows, err := b.data.Daily(ctx, orgID, m.Start(), m.End())
	if err != nil {
		return fmt.Errorf("read daily usage: %w", err)
	}
	byDay := map[string]DayRow{}
	for _, r := range rows {
		byDay[r.Day.UTC().Format("2006-01-02")] = r
	}
	points := make([]DailyPoint, 0, m.Days())
	for d := m.Start(); d.Before(m.End()); d = d.AddDate(0, 0, 1) {
		key := d.Format("2006-01-02")
		r := byDay[key]
		cost := r.CostUSD
		if cost.IsZero() {
			cost = decimal.Zero
		}
		points = append(points, DailyPoint{Date: key, Requests: r.Requests, CostUSD: cost})
	}
	prevDays := decimal.NewFromInt(int64(m.Previous().Days()))
	snap.Daily = Daily{Points: points, PrevDailyAvgUSD: prev.CostUSD.Div(prevDays).Round(2), PrevMonthHasUsage: prev.Requests > 0}
	return nil
}

func (b *Builder) teams(ctx context.Context, snap *Snapshot, orgID uint, m Month, cur, prev Totals) error {
	usage, err := b.data.Teams(ctx, orgID, m.Start(), m.End())
	if err != nil {
		return fmt.Errorf("read team usage: %w", err)
	}
	roster, err := b.data.TeamRoster(ctx, orgID)
	if err != nil {
		return fmt.Errorf("read teams: %w", err)
	}
	prevByTeam := map[uint]decimal.Decimal{}
	prevRecorded := prev.Requests > 0 && prev.TeamRows > 0
	if prevRecorded {
		prevUsage, err := b.data.Teams(ctx, orgID, m.Previous().Start(), m.Previous().End())
		if err != nil {
			return fmt.Errorf("read previous team usage: %w", err)
		}
		for _, t := range prevUsage {
			prevByTeam[t.TeamID] = t.CostUSD
		}
	}
	rosterByID := map[uint]TeamRoster{}
	for _, t := range roster {
		rosterByID[t.TeamID] = t
	}
	out := Teams{PrevRecorded: prevRecorded}
	seen := map[uint]bool{}
	for _, u := range usage {
		row := TeamRow{TeamID: u.TeamID, Name: u.Name, Requests: u.Requests, Tokens: u.Tokens, CostUSD: u.CostUSD,
			MembersUsing: u.MembersUsing, Share: share(u.CostUSD, cur.CostUSD)}
		if prevRecorded {
			p := prevByTeam[u.TeamID]
			row.PrevCostUSD = &p
		}
		if u.TeamID == 0 {
			row.Name = "No team"
			out.NoTeam = &row
			continue
		}
		if r, ok := rosterByID[u.TeamID]; ok {
			row.Roster = r.Members
			if row.Name == "" {
				row.Name = r.Name
			}
		}
		if row.Name == "" {
			row.Name = fmt.Sprintf("Team %d", u.TeamID)
		}
		seen[u.TeamID] = true
		out.Rows = append(out.Rows, row)
	}
	sort.SliceStable(out.Rows, func(i, j int) bool { return out.Rows[i].CostUSD.GreaterThan(out.Rows[j].CostUSD) })
	for _, r := range roster {
		if !seen[r.TeamID] {
			out.Idle = append(out.Idle, TeamRow{TeamID: r.TeamID, Name: r.Name, Roster: r.Members, CostUSD: decimal.Zero})
		}
	}
	snap.Teams = out
	return nil
}

func (b *Builder) models(ctx context.Context, snap *Snapshot, orgID uint, m Month, cur Totals) error {
	rows, err := b.data.Models(ctx, orgID, m.Start(), m.End())
	if err != nil {
		return fmt.Errorf("read model usage: %w", err)
	}
	all := mergeModels(rows, cur.CostUSD)
	out := Models{All: all}
	if len(all) <= TopN+1 {
		out.Top = all
	} else {
		out.Top = all[:TopN]
		other := ModelRow{Model: fmt.Sprintf("%d other models", len(all)-TopN), CostUSD: decimal.Zero}
		for _, r := range all[TopN:] {
			other.Requests += r.Requests
			other.InputTokens += r.InputTokens
			other.OutputTokens += r.OutputTokens
			other.CacheReadTokens += r.CacheReadTokens
			other.CacheWriteTokens += r.CacheWriteTokens
			other.CostUSD = other.CostUSD.Add(r.CostUSD)
		}
		other.Share = share(other.CostUSD, cur.CostUSD)
		other.IDs = []string{all[TopN].Model}
		out.Other = &other
	}
	snap.Models = out
	snap.Summary.Models = len(all)
	if len(all) > 0 {
		top := all[0]
		snap.Summary.TopModel = &top
		most := all[0]
		for _, r := range all {
			if r.Requests > most.Requests {
				most = r
			}
		}
		snap.Summary.MostRequested = &most
	}
	return nil
}

func (b *Builder) members(ctx context.Context, snap *Snapshot, orgID uint, m Month, cur Totals) error {
	rows, err := b.data.Members(ctx, orgID, m.Start(), m.End())
	if err != nil {
		return fmt.Errorf("read member usage: %w", err)
	}
	prevRows, err := b.data.Members(ctx, orgID, m.Previous().Start(), m.Previous().End())
	if err != nil {
		return fmt.Errorf("read previous member usage: %w", err)
	}
	prevByUser := map[string]MemberUsage{}
	for _, p := range prevRows {
		prevByUser[p.UserID] = p
	}
	all := make([]MemberRow, 0, len(rows))
	present := map[string]bool{}
	for _, r := range rows {
		if r.Requests == 0 {
			continue
		}
		present[r.UserID] = true
		row := MemberRow{UserID: r.UserID, Name: r.Name, Email: r.Email, Team: r.Team, Requests: r.Requests,
			TotalTokens: r.TotalTokens, CacheReadTokens: r.CacheReadTokens, CostUSD: r.CostUSD, Agent: r.Agent}
		if r.TotalTokens > 0 {
			s := float64(r.CacheReadTokens) / float64(r.TotalTokens)
			row.CachedShare = &s
		}
		if p, ok := prevByUser[r.UserID]; ok && p.Requests > 0 {
			c, t := p.CostUSD, p.TotalTokens
			row.PrevCostUSD, row.PrevTokens = &c, &t
		}
		all = append(all, row)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if c := all[i].CostUSD.Cmp(all[j].CostUSD); c != 0 {
			return c > 0
		}
		return all[i].UserID < all[j].UserID
	})
	byTokens := append([]MemberRow(nil), all...)
	sort.SliceStable(byTokens, func(i, j int) bool {
		if byTokens[i].TotalTokens != byTokens[j].TotalTokens {
			return byTokens[i].TotalTokens > byTokens[j].TotalTokens
		}
		return byTokens[i].UserID < byTokens[j].UserID
	})
	out := Members{All: all, OthersCost: decimal.Zero}
	out.ByCost = all[:min(TopN, len(all))]
	out.ByTokens = byTokens[:min(TopN, len(byTokens))]
	if len(all) > TopN {
		out.OthersCount = len(all) - TopN
		for _, r := range all[TopN:] {
			out.OthersCost = out.OthersCost.Add(r.CostUSD)
		}
		for _, r := range byTokens[TopN:] {
			out.OthersTokens += r.TotalTokens
		}
	}
	for _, p := range prevRows {
		if p.Requests > 0 && !present[p.UserID] {
			out.Departed++
		}
	}
	snap.Members = out
	return nil
}

func (b *Builder) reliabilitySection(ctx context.Context, snap *Snapshot, orgID uint, m Month, cur, prev Totals) error {
	out := Reliability{Recorded: cur.LatencyRows > 0, PrevRecorded: prev.LatencyRows > 0, Errors: []ErrorClass{}}
	if b.reliability != nil && cur.Requests > 0 {
		rel, err := b.reliability.GetAnalyticsReliability(ctx, orgQuery(orgID, m))
		if err != nil {
			return fmt.Errorf("read reliability: %w", err)
		}
		rate := rel.ErrorRate
		out.ErrorRate, out.ErrorCount = &rate, rel.ErrorCount
		out.P50MS, out.P95MS, out.TTFTP95MS = rel.P50DurationMS, rel.P95DurationMS, rel.P95TTFTMS
		if rel.RequestCount > 0 {
			s := float64(rel.StreamCount) / float64(rel.RequestCount)
			out.StreamShare = &s
		}
		for _, e := range rel.Errors {
			out.Errors = append(out.Errors, ErrorClass{Class: e.ErrorClass, Count: e.Count})
		}
	}
	if b.reliability != nil && out.PrevRecorded {
		rel, err := b.reliability.GetAnalyticsReliability(ctx, orgQuery(orgID, m.Previous()))
		if err != nil {
			return fmt.Errorf("read previous reliability: %w", err)
		}
		rate := rel.ErrorRate
		out.PrevErrorRate, out.PrevP50MS, out.PrevP95MS = &rate, rel.P50DurationMS, rel.P95DurationMS
	}
	snap.Reliability = out
	snap.Summary.ErrorCount = out.ErrorCount
	snap.Summary.ErrorRate = out.ErrorRate
	snap.Summary.PrevErrorRate = out.PrevErrorRate
	return nil
}

func (b *Builder) routingSection(ctx context.Context, snap *Snapshot, orgID uint, m Month) error {
	if b.routing == nil || snap.Summary.Requests == 0 {
		return nil
	}
	rep, err := b.routing.Report(ctx, orgQuery(orgID, m), routinginsights.GranularityDay, routinginsights.Options{})
	if err != nil {
		return fmt.Errorf("read routing report: %w", err)
	}
	if rep == nil || rep.Totals.Requests == 0 {
		return nil
	}
	out := &Routing{Requests: rep.Totals.Requests, CostUSD: rep.Totals.SpendUSD, SavingsUSD: rep.Totals.SavingsUSD,
		Fallbacks: rep.Totals.Fallbacks}
	if rep.Totals.RoutedShare != nil {
		out.RoutedShare = *rep.Totals.RoutedShare
	}
	tiers := append([]routinginsights.TierRow(nil), rep.ByTier...)
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].Rank < tiers[j].Rank })
	for _, t := range tiers {
		out.Tiers = append(out.Tiers, TierShare{Tier: t.Tier, Requests: t.Requests,
			Share: float64(t.Requests) / float64(rep.Totals.Requests)})
	}
	snap.Routing = out
	return nil
}

// clientLabels names the coding tools the telemetry adapters know.
var clientLabels = map[string]string{
	"claude-code":   "Claude Code",
	"claude-cowork": "Cowork",
	"codex-cli":     "Codex CLI",
	"codex-app":     "Codex App",
	"copilot-cli":   "Copilot CLI",
	"oh-my-pi":      "Oh My Pi",
	"pi":            "Pi",
	"opencode":      "OpenCode",
	"jan-agent":     "Jan Agent",
}

// maxClientRows is how many tools are listed before folding into "Other".
const maxClientRows = 4

func (b *Builder) sessionsSection(ctx context.Context, snap *Snapshot, orgID uint, m Month, cur Totals) error {
	if b.features == nil {
		return nil
	}
	on, err := b.features.FeatureEnabled(ctx, orgID, insightsFeature)
	if err != nil {
		return fmt.Errorf("read insights switch: %w", err)
	}
	if !on {
		return nil
	}
	st, err := b.data.Sessions(ctx, orgID, m.Start(), m.End())
	if err != nil {
		return fmt.Errorf("read sessions: %w", err)
	}
	prev, err := b.data.Sessions(ctx, orgID, m.Previous().Start(), m.Previous().End())
	if err != nil {
		return fmt.Errorf("read previous sessions: %w", err)
	}
	out := &Sessions{Sessions: st.Sessions, PrevSessions: prev.Sessions, Members: st.Members, Commits: st.Commits,
		PullRequests: st.PullRequests, LinesAdded: st.LinesAdded, ActiveHours: st.ActiveSeconds / 3600,
		RebuiltFromAPI: st.RebuiltFromAPI, MeteredCostUSD: st.MeteredCostUSD, MeteredShare: share(st.MeteredCostUSD, cur.CostUSD)}
	clients := append([]ClientUsage(nil), st.Clients...)
	sort.SliceStable(clients, func(i, j int) bool { return clients[i].Sessions > clients[j].Sessions })
	var other *ClientRow
	var otherNames []string
	for i, c := range clients {
		label := clientLabels[c.Client]
		if label == "" {
			label = c.Client
		}
		if i < maxClientRows {
			out.Clients = append(out.Clients, ClientRow{Client: c.Client, Label: label, Sessions: c.Sessions,
				Members: c.Members, MeteredCost: c.MeteredCost, Share: ratio(c.Sessions, st.Sessions)})
			continue
		}
		if other == nil {
			other = &ClientRow{Client: "other", MeteredCost: decimal.Zero}
		}
		other.Sessions += c.Sessions
		other.Members += c.Members
		other.MeteredCost = other.MeteredCost.Add(c.MeteredCost)
		otherNames = append(otherNames, label)
	}
	if other != nil {
		other.Label = "Other (" + strings.Join(otherNames, ", ") + ")"
		other.Share = ratio(other.Sessions, st.Sessions)
		out.Clients = append(out.Clients, *other)
	}
	snap.Sessions = out
	return nil
}

func ratio(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total)
}

func orgQuery(orgID uint, m Month) tokenusage.AnalyticsQuery {
	id := orgID
	return tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &id}, StartDate: m.Start(), EndDate: m.End()}
}
