package render

import (
	"archive/zip"
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/usagereport"
)

// CSVFileNames are the files of the CSV bundle, in order.
var CSVFileNames = []string{"summary.csv", "daily.csv", "teams.csv", "models.csv", "members.csv", "sessions.csv"}

// Zip writes the CSV bundle. Money is written as exact decimals and
// fractions as plain numbers, so a spreadsheet can sum them.
func Zip(w io.Writer, s *usagereport.Snapshot) error {
	zw := zip.NewWriter(w)
	modified := s.GeneratedAt
	if modified.IsZero() {
		modified = time.Now().UTC()
	}
	files := []struct {
		name string
		rows [][]string
	}{
		{"summary.csv", summaryRows(s)},
		{"daily.csv", dailyRows(s)},
		{"teams.csv", teamRows(s)},
		{"models.csv", modelRows(s)},
		{"members.csv", memberRows(s)},
		{"sessions.csv", sessionRows(s)},
	}
	for _, f := range files {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: modified})
		if err != nil {
			return err
		}
		cw := csv.NewWriter(fw)
		if err := cw.WriteAll(f.rows); err != nil {
			return err
		}
	}
	return zw.Close()
}

// cell neutralises spreadsheet formula injection in free text (a member or
// team name is chosen by a person): a leading =, +, -, @, tab or CR gets a
// quote.
func cell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func i64(n int64) string           { return strconv.FormatInt(n, 10) }
func dec(d decimal.Decimal) string { return d.String() }
func frac(f float64) string        { return strconv.FormatFloat(f, 'f', 6, 64) }
func optDec(d *decimal.Decimal) string {
	if d == nil {
		return ""
	}
	return d.String()
}

func optFrac(f *float64) string {
	if f == nil {
		return ""
	}
	return frac(*f)
}

func optI64(n *int64) string {
	if n == nil {
		return ""
	}
	return i64(*n)
}

func summaryRows(s *usagereport.Snapshot) [][]string {
	sum := s.Summary
	return [][]string{
		{"metric", s.Period.Month, s.Previous.Month},
		{"usage_cost_usd", dec(sum.CostUSD), dec(sum.PrevCostUSD)},
		{"usage_cost_per_day_usd", dec(sum.CostPerDayUSD), dec(sum.PrevCostPerDay)},
		{"requests", i64(sum.Requests), i64(sum.PrevRequests)},
		{"total_tokens", i64(sum.TotalTokens), i64(sum.PrevTotalTokens)},
		{"input_tokens", i64(sum.InputTokens), ""},
		{"output_tokens", i64(sum.OutputTokens), ""},
		{"cache_read_tokens", i64(sum.CacheReadTokens), ""},
		{"cache_write_tokens", i64(sum.CacheWriteTokens), ""},
		{"active_members", i64(sum.ActiveMembers), i64(sum.PrevActiveMembers)},
		{"roster_members", i64(sum.RosterMembers), ""},
		{"active_agents", i64(sum.ActiveAgents), ""},
		{"active_api_keys", i64(sum.ActiveKeys), optI64(sum.PrevActiveKeys)},
		{"models", strconv.Itoa(sum.Models), ""},
		{"model_ids", i64(sum.ModelIDs), i64(sum.PrevModelIDs)},
		{"errors", i64(sum.ErrorCount), ""},
		{"error_rate", optFrac(sum.ErrorRate), optFrac(sum.PrevErrorRate)},
		{"no_team_usage_cost_usd", dec(sum.NoTeamCostUSD), ""},
		{"organization", cell(s.Organization.Name), ""},
		{"generated_at", s.GeneratedAt.UTC().Format(time.RFC3339), ""},
		{"partial", strconv.FormatBool(s.Partial), ""},
	}
}

func dailyRows(s *usagereport.Snapshot) [][]string {
	rows := [][]string{{"date", "requests", "usage_cost_usd"}}
	for _, p := range s.Daily.Points {
		rows = append(rows, []string{p.Date, i64(p.Requests), dec(p.CostUSD)})
	}
	return rows
}

func teamRows(s *usagereport.Snapshot) [][]string {
	rows := [][]string{{"team_id", "team", "roster", "members_using", "requests", "tokens", "usage_cost_usd", "share", "prev_usage_cost_usd"}}
	add := func(t usagereport.TeamRow) {
		rows = append(rows, []string{strconv.FormatUint(uint64(t.TeamID), 10), cell(t.Name), i64(t.Roster), i64(t.MembersUsing),
			i64(t.Requests), i64(t.Tokens), dec(t.CostUSD), frac(t.Share), optDec(t.PrevCostUSD)})
	}
	for _, t := range s.Teams.Rows {
		add(t)
	}
	for _, t := range s.Teams.Idle {
		add(t)
	}
	if s.Teams.NoTeam != nil {
		add(*s.Teams.NoTeam)
	}
	return rows
}

func modelRows(s *usagereport.Snapshot) [][]string {
	rows := [][]string{{"model", "model_ids", "providers", "requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "usage_cost_usd", "share"}}
	for _, m := range s.Models.All {
		rows = append(rows, []string{cell(m.Model), cell(strings.Join(m.IDs, " ")), cell(strings.Join(m.Providers, " ")), i64(m.Requests),
			i64(m.InputTokens), i64(m.OutputTokens), i64(m.CacheReadTokens), i64(m.CacheWriteTokens), dec(m.CostUSD), frac(m.Share)})
	}
	return rows
}

func memberRows(s *usagereport.Snapshot) [][]string {
	rows := [][]string{{"user_id", "name", "email", "team", "requests", "total_tokens", "cache_read_tokens", "cached_share", "usage_cost_usd", "prev_usage_cost_usd", "prev_total_tokens", "kind"}}
	for _, m := range s.Members.All {
		kind := "member"
		if m.Agent {
			kind = "agent"
		}
		rows = append(rows, []string{cell(m.UserID), cell(m.Name), cell(m.Email), cell(m.Team), i64(m.Requests), i64(m.TotalTokens),
			i64(m.CacheReadTokens), optFrac(m.CachedShare), dec(m.CostUSD), optDec(m.PrevCostUSD), optI64(m.PrevTokens), kind})
	}
	return rows
}

func sessionRows(s *usagereport.Snapshot) [][]string {
	rows := [][]string{{"tool", "sessions", "members", "metered_cost_usd", "share_of_sessions"}}
	if s.Sessions == nil {
		return rows
	}
	for _, c := range s.Sessions.Clients {
		rows = append(rows, []string{cell(c.Label), i64(c.Sessions), i64(c.Members), dec(c.MeteredCost), frac(c.Share)})
	}
	return rows
}

// FileBase is the download name stem: tokamak-usage-<slug>-<YYYY-MM>.
func FileBase(s *usagereport.Snapshot) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s.Organization.Name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = fmt.Sprintf("org-%d", s.Organization.ID)
	}
	name := "tokamak-usage-" + slug + "-" + s.Period.Month
	if s.Partial {
		name += "-partial"
	}
	return name
}
