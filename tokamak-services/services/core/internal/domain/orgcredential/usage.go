package orgcredential

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

// The usage split answers one question for every BYOK surface: of this
// organization's metered traffic, what did Tokamak serve (and bill at list),
// what did the organization's own keys serve (metered at the internal price,
// charged nothing), and what fell back from a failed key to Tokamak.

// Source labels on the split.
const (
	SourceTokamak        = "tokamak"
	SourceOrgKey         = "org_key"
	SourceOrgKeyFallback = "org_key_fallback"
)

// UsageSplit is GET /v1/admin/active-org/byok/usage.
type UsageSplit struct {
	From, To  time.Time
	Days      int
	Totals    UsageTotals
	BySource  []SourceLine
	Daily     []DayLine
	TopModels []ModelLine
	// ByMember is the top members by metered cost, with their key share.
	ByMember []MemberLine
}

// MemberLine is one member's traffic in the window.
type MemberLine struct {
	UserID         string
	Email          string
	Requests       int64
	ViaKeyRequests int64
	UsageCostUSD   string
	// Name and PrincipalKind ("agent") label an organization's agent, which
	// has no email. Empty for people.
	Name          string
	PrincipalKind string
}

// UsageTotals are the window's headline figures (decimal strings).
type UsageTotals struct {
	UsageCostUSD        string
	TokamakUSD          string
	ViaKeysCostUSD      string
	ViaKeysListValueUSD string
	ChargedUSD          string
	RequestsTotal       int64
	RequestsViaKeys     int64
	FallbackRequests    int64
	FallbackUSD         string
}

// SourceLine is one source (and, for org keys, one key).
type SourceLine struct {
	Source       string
	CredentialID string
	Alias        string
	Requests     int64
	UsageCostUSD string
	ChargedUSD   string
}

// DayLine is one UTC day.
type DayLine struct {
	Date        string
	TokamakUSD  string
	OrgKeyUSD   string
	FallbackUSD string
}

// ModelLine is one model.
type ModelLine struct {
	Model        string
	ServedBy     string // org_key | tokamak | mixed
	Requests     int64
	ListValueUSD string
	UsageCostUSD string
	ChargedUSD   string
}

func dec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}

// money is a decimal string exact to a millionth of a dollar: BYOK traffic is
// often priced in fractions of a cent, and rounding to cents here would make
// an internal price and its list value read the same.
func money(d decimal.Decimal) string { return d.Round(6).StringFixed(6) }

// BudgetSplit is the Budgets page's "Tokamak · your keys" line under each
// shared organization or team budget.
func (s *Service) BudgetSplit(ctx context.Context, orgID uint) ([]BudgetSplitLine, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return nil, err
	}
	lines, err := s.repo.BudgetSplit(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range lines {
		used, key := dec(lines[i].UsedCostUSD), dec(lines[i].OrgKeyCostUSD)
		if key.GreaterThan(used) {
			key = used // rows still settling; never show more than the budget counted
		}
		lines[i].UsedCostUSD, lines[i].OrgKeyCostUSD, lines[i].TokamakCostUSD = money(used), money(key), money(used.Sub(key))
	}
	return lines, nil
}

// Usage computes the split over the last `days` days (1–90).
func (s *Service) Usage(ctx context.Context, orgID uint, days int) (UsageSplit, error) {
	if err := s.requireEnabled(ctx, orgID); err != nil {
		return UsageSplit{}, err
	}
	if days <= 0 || days > 90 {
		days = 7
	}
	// Whole UTC days, today included, so the daily series adds up to the totals.
	to := s.now().UTC()
	from := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(days - 1))
	rows, err := s.repo.UsageRows(ctx, orgID, from, to)
	if err != nil {
		return UsageSplit{}, err
	}
	creds, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		return UsageSplit{}, err
	}
	byID := map[int64]Credential{}
	for _, c := range creds {
		byID[c.ID] = c
	}

	type acc struct {
		requests         int64
		usage, list, chg decimal.Decimal
	}
	var tok, key, fb acc
	sources := map[string]*acc{}
	sourceOrder := []string{}
	days_ := map[string]*[3]decimal.Decimal{}
	models := map[string]*struct {
		acc
		served map[string]bool
	}{}
	for _, r := range rows {
		u, l, c := dec(r.UsageCostUSD), dec(r.ListCostUSD), dec(r.ChargedUSD)
		var target *acc
		srcKey := r.Source
		switch r.Source {
		case SourceOrgKey:
			target = &key
			if r.CredentialID != nil {
				pub := byID[*r.CredentialID].PublicID
				if pub == "" {
					pub = "deleted"
				}
				srcKey = r.Source + ":" + pub
			}
		case SourceOrgKeyFallback:
			target = &fb
		default:
			target = &tok
			srcKey = SourceTokamak
		}
		target.requests += r.Requests
		target.usage = target.usage.Add(u)
		target.list = target.list.Add(l)
		target.chg = target.chg.Add(c)
		sa, ok := sources[srcKey]
		if !ok {
			sa = &acc{}
			sources[srcKey] = sa
			sourceOrder = append(sourceOrder, srcKey)
		}
		sa.requests += r.Requests
		sa.usage = sa.usage.Add(u)
		sa.chg = sa.chg.Add(c)

		day := r.Day.UTC().Format("2006-01-02")
		dl, ok := days_[day]
		if !ok {
			dl = &[3]decimal.Decimal{}
			days_[day] = dl
		}
		switch r.Source {
		case SourceOrgKey:
			dl[1] = dl[1].Add(u)
		case SourceOrgKeyFallback:
			dl[2] = dl[2].Add(u)
		default:
			dl[0] = dl[0].Add(u)
		}

		m, ok := models[r.Model]
		if !ok {
			m = &struct {
				acc
				served map[string]bool
			}{served: map[string]bool{}}
			models[r.Model] = m
		}
		m.requests += r.Requests
		m.usage = m.usage.Add(u)
		m.chg = m.chg.Add(c)
		if r.Source == SourceOrgKey {
			m.list = m.list.Add(l)
			m.served[SourceOrgKey] = true
		} else {
			m.list = m.list.Add(u)
			m.served[SourceTokamak] = true
		}
	}

	out := UsageSplit{From: from, To: to, Days: days}
	total := tok.usage.Add(key.usage).Add(fb.usage)
	out.Totals = UsageTotals{
		UsageCostUSD:        money(total),
		TokamakUSD:          money(tok.usage.Add(fb.usage)),
		ViaKeysCostUSD:      money(key.usage),
		ViaKeysListValueUSD: money(key.list),
		ChargedUSD:          money(tok.chg.Add(fb.chg)),
		RequestsTotal:       tok.requests + key.requests + fb.requests,
		RequestsViaKeys:     key.requests,
		FallbackRequests:    fb.requests,
		FallbackUSD:         money(fb.usage),
	}
	for _, k := range sourceOrder {
		a := sources[k]
		line := SourceLine{Source: k, Requests: a.requests, UsageCostUSD: money(a.usage), ChargedUSD: money(a.chg)}
		if len(k) > len(SourceOrgKey)+1 && k[:len(SourceOrgKey)+1] == SourceOrgKey+":" {
			line.Source = SourceOrgKey
			line.CredentialID = k[len(SourceOrgKey)+1:]
			line.Alias = "Deleted key"
			for _, c := range creds {
				if c.PublicID == line.CredentialID {
					line.Alias = c.Alias
				}
			}
		}
		out.BySource = append(out.BySource, line)
	}
	sort.SliceStable(out.BySource, func(i, j int) bool {
		return dec(out.BySource[i].UsageCostUSD).GreaterThan(dec(out.BySource[j].UsageCostUSD))
	})
	for d := 0; d < days; d++ {
		day := from.AddDate(0, 0, d).Format("2006-01-02")
		zero := money(decimal.Zero)
		line := DayLine{Date: day, TokamakUSD: zero, OrgKeyUSD: zero, FallbackUSD: zero}
		if v, ok := days_[day]; ok {
			line.TokamakUSD, line.OrgKeyUSD, line.FallbackUSD = money(v[0]), money(v[1]), money(v[2])
		}
		out.Daily = append(out.Daily, line)
	}
	for name, m := range models {
		served := SourceTokamak
		switch {
		case m.served[SourceOrgKey] && m.served[SourceTokamak]:
			served = "mixed"
		case m.served[SourceOrgKey]:
			served = SourceOrgKey
		}
		out.TopModels = append(out.TopModels, ModelLine{Model: name, ServedBy: served, Requests: m.requests,
			ListValueUSD: money(m.list), UsageCostUSD: money(m.usage), ChargedUSD: money(m.chg)})
	}
	sort.Slice(out.TopModels, func(i, j int) bool {
		return dec(out.TopModels[i].UsageCostUSD).GreaterThan(dec(out.TopModels[j].UsageCostUSD))
	})
	if len(out.TopModels) > 10 {
		out.TopModels = out.TopModels[:10]
	}
	members, err := s.repo.MemberUsage(ctx, orgID, from, to, 20)
	if err != nil {
		return UsageSplit{}, err
	}
	ids := []uint{}
	for _, m := range members {
		if n, err := strconv.ParseUint(m.UserID, 10, 64); err == nil {
			ids = append(ids, uint(n))
		}
	}
	emails, err := s.repo.UserEmails(ctx, ids)
	if err != nil {
		return UsageSplit{}, err
	}
	for _, m := range members {
		line := MemberLine{UserID: m.UserID, Requests: m.Requests, ViaKeyRequests: m.ViaKeyRequests, UsageCostUSD: money(dec(m.UsageCostUSD))}
		if n, err := strconv.ParseUint(m.UserID, 10, 64); err == nil {
			line.Email = emails[uint(n)]
		}
		if m.Agent {
			line.Name, line.PrincipalKind = m.AgentName, "agent"
		}
		out.ByMember = append(out.ByMember, line)
	}
	return out, nil
}
