package usagereport

import (
	"fmt"
	"time"
)

// noTeamBriefShare is the no-team share of cost from which the brief calls it
// out: below it, unbound keys are noise rather than a finding.
const noTeamBriefShare = 0.10

// Brief writes the "Month in brief" bullets from the snapshot's own figures.
// It is deterministic — the same snapshot always gives the same text — and
// says nothing the sections below do not show.
func Brief(s *Snapshot) []string {
	sum := s.Summary
	if sum.Requests == 0 {
		return []string{fmt.Sprintf("No metered usage was recorded in %s.", s.Period.Label)}
	}
	var out []string

	first := fmt.Sprintf("Usage cost was %s", FormatUSD(sum.CostUSD))
	if c := sum.CostPerDayChange; c != nil {
		switch {
		case abs(*c) < 0.0005:
			first += ", the same per day as " + s.Previous.Label
		case *c < 0:
			first += fmt.Sprintf(", down %s per day from %s", FormatPct(-*c), s.Previous.Label)
		default:
			first += fmt.Sprintf(", up %s per day from %s", FormatPct(*c), s.Previous.Label)
		}
	}
	first += "."
	if sum.BusiestDay != nil {
		if d, err := time.Parse("2006-01-02", sum.BusiestDay.Date); err == nil {
			first += fmt.Sprintf(" The busiest day was %s (%s).", d.Format("2 Jan"), FormatUSD(sum.BusiestDay.CostUSD))
		}
	}
	out = append(out, first)

	if sum.TopModel != nil {
		line := fmt.Sprintf("%s was the largest model at %s of usage cost", sum.TopModel.Model, FormatPct(sum.TopModel.Share))
		if sum.MostRequested != nil && sum.MostRequested.Model != sum.TopModel.Model {
			line += fmt.Sprintf(", and %s handled the most requests (%s)", sum.MostRequested.Model, FormatInt(sum.MostRequested.Requests))
		}
		out = append(out, line+".")
	}

	if s.Teams.NoTeam != nil && s.Teams.NoTeam.Share >= noTeamBriefShare {
		out = append(out, fmt.Sprintf("%s of usage cost has no team, because the API keys that made those requests are not bound to a team.",
			FormatPct(s.Teams.NoTeam.Share)))
	}

	if s.Sessions != nil && s.Sessions.Sessions > 0 {
		out = append(out, fmt.Sprintf("%s coding sessions from %s members produced %s commits and %s pull requests.",
			FormatInt(s.Sessions.Sessions), FormatInt(s.Sessions.Members), FormatInt(s.Sessions.Commits), FormatInt(s.Sessions.PullRequests)))
	}
	return out
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
