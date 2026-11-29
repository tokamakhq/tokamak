package render

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/usagereport"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func f64(f float64) *float64 { return &f }

func sample(partial bool, sessions bool) *usagereport.Snapshot {
	sep := usagereport.Month{Year: 2026, Month: time.September}
	period := func(m usagereport.Month) usagereport.Period {
		return usagereport.Period{Month: m.String(), Label: m.Label(), Start: m.Start(), End: m.End(), Days: m.Days()}
	}
	prevCost := d("6776.28")
	small := d("0.15")
	prevTok := int64(23111)
	s := &usagereport.Snapshot{
		SchemaVersion: 1,
		Organization:  usagereport.OrgRef{ID: 1, PublicID: "org_x", Name: "Acme <Labs>"},
		Period:        period(sep), Previous: period(sep.Previous()),
		GeneratedAt: time.Date(2026, 10, 1, 9, 14, 0, 0, time.UTC), Partial: partial,
		Summary: usagereport.Summary{CostUSD: d("49791.93"), PrevCostUSD: d("57388.04"), Requests: 282616, PrevRequests: 308687,
			TotalTokens: 55494815654, CacheReadTokens: 49204856676, ActiveMembers: 23, PrevActiveMembers: 24, RosterMembers: 45,
			ActiveKeys: 44, Models: 27, ModelIDs: 38, ErrorRate: f64(0.0096), ErrorCount: 2720,
			CostChange: f64(-0.1324), CostPerDayChange: f64(-0.1034), RequestsChange: f64(-0.0845),
			BusiestDay: &usagereport.DailyPoint{Date: "2026-09-17", CostUSD: d("3270.70"), Requests: 14229}},
		Brief: []string{"Usage cost was $49,791.93."},
		Daily: usagereport.Daily{PrevDailyAvgUSD: d("1851.23"), PrevMonthHasUsage: true},
		Teams: usagereport.Teams{
			Rows:   []usagereport.TeamRow{{TeamID: 5, Name: "=HYPERLINK(\"x\")", Roster: 6, MembersUsing: 6, Requests: 65974, CostUSD: d("7804.07"), Share: 0.157}},
			Idle:   []usagereport.TeamRow{{TeamID: 6, Name: "Sigma & Infra", Roster: 2}},
			NoTeam: &usagereport.TeamRow{Name: "No team", MembersUsing: 21, Requests: 126575, CostUSD: d("26565.77"), Share: 0.534},
		},
		Models: usagereport.Models{
			Top: []usagereport.ModelRow{{Model: "gpt-6-astra", Requests: 21026, InputTokens: 822626577, CostUSD: d("8403.76"), Share: 0.169}},
			All: []usagereport.ModelRow{{Model: "gpt-6-astra", IDs: []string{"gpt-6-astra", "openai/gpt-6-astra"}, Providers: []string{"Jan Router", "codex"}, Requests: 21026, CostUSD: d("8403.76"), Share: 0.169}},
		},
		Members: usagereport.Members{
			ByCost: []usagereport.MemberRow{
				{UserID: "828", Name: "Ashley Tran", Team: "Robot Control", CostUSD: d("6773.64"), PrevCostUSD: &prevCost},
				{UserID: "6630", Name: "Jia Qi Yip", Team: "Brain", CostUSD: d("6612.83"), PrevCostUSD: &small, TotalTokens: 6027818773, PrevTokens: &prevTok},
				{UserID: "9", Email: "x@example.com", CostUSD: d("1")},
			},
			ByTokens:    []usagereport.MemberRow{{UserID: "6630", Name: "Jia Qi Yip", TotalTokens: 6027818773, CachedShare: f64(0.885), PrevCostUSD: &small, PrevTokens: &prevTok}},
			OthersCount: 13, OthersCost: d("6287.34"), OthersTokens: 5252002674, Departed: 4,
		},
		Reliability: usagereport.Reliability{Recorded: true, ErrorRate: f64(0.0096), ErrorCount: 2720, P50MS: f64(7062), P95MS: f64(51548),
			Errors: []usagereport.ErrorClass{{Class: "client_cancelled", Count: 1195}}},
		Routing: &usagereport.Routing{Requests: 2333, RoutedShare: 0.0083, Tiers: []usagereport.TierShare{{Tier: "fast", Share: 0.105}, {Tier: "frontier", Share: 0.851}},
			CostUSD: d("190.08"), SavingsUSD: d("2.43"), Fallbacks: 18},
	}
	for day := 1; day <= 30; day++ {
		s.Daily.Points = append(s.Daily.Points, usagereport.DailyPoint{Date: time.Date(2026, 9, day, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), CostUSD: d("1500"), Requests: 9000})
	}
	if sessions {
		s.Sessions = &usagereport.Sessions{Sessions: 2255, Members: 18, Commits: 1106, PullRequests: 207, LinesAdded: 319407, RebuiltFromAPI: 1599,
			MeteredCostUSD: d("26322.67"), MeteredShare: 0.529,
			Clients: []usagereport.ClientRow{{Client: "claude-code", Label: "Claude Code", Sessions: 1771, Members: 16, MeteredCost: d("21699.77"), Share: 0.785}}}
	}
	return s
}

func renderHTML(t *testing.T, s *usagereport.Snapshot) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, HTML(&buf, "rpt-1", s))
	return buf.String()
}

func TestHTMLReport(t *testing.T) {
	out := renderHTML(t, sample(false, true))
	for _, want := range []string{
		"Acme &lt;Labs&gt; · September 2026", // names are escaped
		"$49,791.93", "▼ 13.2%", "[▼ 10.3%/day]", "282,616", "55.49 B", "88.7% are cache reads",
		"Not recorded in August 2026",              // August carried no keys / latency
		"peak 17 Sep", "<svg", "<title>Thu 17 Sep", // chart with native tooltips
		"Sigma &amp; Infra", "keys not bound to a team", "53.4%",
		"gpt-6-astra", "Ashley Tran", "0.0%", "new", // Jia Qi's August was under $1
		"x@example.com", "No team", "13 other members", "4 members active in August 2026",
		"Errors: client cancelled 1,195", "2,333 (0.8%)", "fast / frontier", "$2.43",
		"07</span>Coding sessions", "1,106 · 207", "$26,323",
		"It is not a wallet charge", "summary.csv",
	} {
		require.Contains(t, out, want)
	}
	require.NotContains(t, out, "<script", "the report runs no script")
	require.NotContains(t, out, "Month to date")
}

func TestHTMLPartialAndNoSessions(t *testing.T) {
	out := renderHTML(t, sample(true, false))
	require.Contains(t, out, "Month to date.")
	require.NotContains(t, out, "Coding sessions")
}

func TestZipBundle(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, Zip(&buf, sample(false, true)))
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	files := map[string][][]string{}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
		rc, err := f.Open()
		require.NoError(t, err)
		raw, err := io.ReadAll(rc)
		require.NoError(t, err)
		rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
		require.NoError(t, err, f.Name)
		files[f.Name] = rows
	}
	require.Equal(t, CSVFileNames, names)
	require.Equal(t, []string{"usage_cost_usd", "49791.93", "57388.04"}, files["summary.csv"][1])
	require.Len(t, files["daily.csv"], 31)
	require.Equal(t, `'=HYPERLINK("x")`, files["teams.csv"][1][1], "formula injection is neutralised")
	require.Equal(t, "gpt-6-astra openai/gpt-6-astra", files["models.csv"][1][1])
	require.Equal(t, "Claude Code", files["sessions.csv"][1][0])
}

func TestFileBase(t *testing.T) {
	s := sample(false, false)
	require.Equal(t, "tokamak-usage-acme-labs-2026-09", FileBase(s))
	s.Partial = true
	require.True(t, strings.HasSuffix(FileBase(s), "-partial"))
	s.Organization.Name = "日本"
	require.Equal(t, "tokamak-usage-org-1-2026-09-partial", FileBase(s))
}

func TestNiceCeil(t *testing.T) {
	require.Equal(t, 4000.0, niceCeil(3270.7))
	require.Equal(t, 1000.0, niceCeil(913))
	require.Equal(t, 1.0, niceCeil(0))
}

// An organization's agent is listed with its usage but never reads as a
// person: the HTML marks it, the member count says how many agents ran, and
// members.csv carries a kind column.
func TestAgentMembersAreMarked(t *testing.T) {
	s := sample(false, false)
	agent := usagereport.MemberRow{UserID: "194274", Name: "invoice-reader", CostUSD: d("2"), Agent: true}
	s.Members.ByCost = append(s.Members.ByCost, agent)
	s.Members.All = append(s.Members.All, s.Members.ByCost...)
	s.Summary.ActiveAgents = 1
	out := renderHTML(t, s)
	require.Contains(t, out, "invoice-reader (agent)")
	require.Contains(t, out, "23 active members and 1 agent ·")

	var buf bytes.Buffer
	require.NoError(t, Zip(&buf, s))
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	for _, f := range zr.File {
		if f.Name != "members.csv" && f.Name != "summary.csv" {
			continue
		}
		rc, err := f.Open()
		require.NoError(t, err)
		rows, err := csv.NewReader(rc).ReadAll()
		require.NoError(t, err)
		switch f.Name {
		case "members.csv":
			require.Equal(t, "kind", rows[0][len(rows[0])-1])
			last := rows[len(rows)-1]
			require.Equal(t, []string{"194274", "invoice-reader", "agent"}, []string{last[0], last[1], last[len(last)-1]})
			require.Equal(t, "member", rows[1][len(rows[1])-1])
		case "summary.csv":
			found := false
			for _, r := range rows {
				if r[0] == "active_agents" {
					require.Equal(t, "1", r[1])
					found = true
				}
			}
			require.True(t, found, "summary.csv reports active agents")
		}
	}
}

func TestMemberNameNeverReadsAnAgentAsAPerson(t *testing.T) {
	require.Equal(t, "ci-bot (agent)", memberName(usagereport.MemberRow{UserID: "1", Name: "ci-bot", Agent: true}))
	require.Equal(t, "Agent 7", memberName(usagereport.MemberRow{UserID: "7", Agent: true}))
	require.Equal(t, "Ada", memberName(usagereport.MemberRow{UserID: "2", Name: "Ada"}))
}
