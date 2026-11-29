// Package render turns a usage report snapshot into its downloadable forms: a
// self-contained HTML document (inline CSS, an inline SVG chart, no script;
// it prints to PDF from any browser) and a zip of CSV files.
package render

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"math"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/usagereport"
)

//go:embed report.html.tmpl
var reportTemplate string

//go:embed report.css
var reportCSS string

var tmpl = template.Must(template.New("report").Funcs(funcs).Parse(reportTemplate))

// newThreshold: a previous month under one dollar reads as "new" rather than
// a four-digit percentage.
var newThreshold = decimal.NewFromInt(1)

var funcs = template.FuncMap{
	"usd":  usagereport.FormatUSD,
	"usd0": func(d decimal.Decimal) string { return strings.TrimSuffix(usagereport.FormatUSD(d.Round(0)), ".00") },
	"num":  num,
	"tok":  usagereport.FormatTokens,
	"pct":  usagereport.FormatPct,
	"pctp": func(f *float64) string {
		if f == nil {
			return "—"
		}
		return usagereport.FormatPct(*f)
	},
	"chg": func(f *float64) string {
		if f == nil {
			return "—"
		}
		return usagereport.FormatChange(*f)
	},
	"chgOr": func(f *float64) string {
		if f == nil {
			return ""
		}
		return usagereport.FormatChange(*f)
	},
	"chgInt": func(cur, prev int64) string {
		if prev == 0 {
			return ""
		}
		return usagereport.FormatChange(float64(cur)/float64(prev) - 1)
	},
	"mchg": func(cur decimal.Decimal, prev *decimal.Decimal) string {
		if prev == nil || prev.LessThan(newThreshold) {
			return "new"
		}
		c, _ := cur.Div(*prev).Float64()
		return usagereport.FormatChange(c - 1)
	},
	"tchg": func(cur int64, prevTokens *int64, prevCost *decimal.Decimal) string {
		if prevTokens == nil || *prevTokens == 0 || prevCost == nil || prevCost.LessThan(newThreshold) {
			return "new"
		}
		return usagereport.FormatChange(float64(cur)/float64(*prevTokens) - 1)
	},
	"bar": bar,
	"durp": func(ms *float64) string {
		if ms == nil {
			return "—"
		}
		return usagereport.FormatDuration(*ms)
	},
	"inc":        func(i int) int { return i + 1 },
	"memberName": memberName,
	"teamOf": func(m usagereport.MemberRow) string {
		if m.Team == "" {
			return "No team"
		}
		return m.Team
	},
}

func num(v any) string {
	switch n := v.(type) {
	case int:
		return usagereport.FormatInt(int64(n))
	case int64:
		return usagereport.FormatInt(n)
	case uint:
		return usagereport.FormatInt(int64(n)) //nolint:gosec // report counters are far below MaxInt64
	default:
		return fmt.Sprint(v)
	}
}

func memberName(m usagereport.MemberRow) string {
	switch {
	case m.Agent:
		// An organization's agent, never to be read as a person.
		if m.Name == "" {
			return "Agent " + m.UserID
		}
		return m.Name + " (agent)"
	case m.Name != "":
		return m.Name
	case m.Email != "":
		return m.Email
	default:
		return "User " + m.UserID
	}
}

// bar is a share with its meter. It is built from a number only, so it is
// safe to mark as HTML.
func bar(f float64) template.HTML {
	w := math.Max(0, math.Min(100, f*100))
	return template.HTML(fmt.Sprintf(`<div class="share">%s<s><i style="width:%.2f%%"></i></s></div>`, usagereport.FormatPct(f), w)) //nolint:gosec // numeric only
}

type view struct {
	S            *usagereport.Snapshot
	ReportID     string
	CSS          template.CSS
	PeriodRange  string
	Generated    string
	CacheShare   string
	MembersDelta string
	KeysDelta    string
	ErrorDelta   string
	PeakLabel    string
	PrevShort    string
	Chart        template.HTML
	IdleNames    string
	IdleRoster   int64
	ErrorList    string
	TierNames    string
	TierShares   string
	CSVFiles     []string
}

// HTML writes the report document.
func HTML(w io.Writer, reportID string, s *usagereport.Snapshot) error {
	v := view{S: s, ReportID: reportID, CSS: template.CSS(reportCSS), CSVFiles: CSVFileNames} //nolint:gosec // reportCSS is an embedded constant, not user input
	last := s.Period.End.Add(-time.Second)
	v.PeriodRange = s.Period.Start.Format("2 Jan 2006 15:04") + " – " + last.Format("2 Jan 2006 15:04:05")
	v.Generated = s.GeneratedAt.UTC().Format("2 Jan 2006, 15:04")
	v.PrevShort = s.Previous.Start.Format("Jan")
	sum := s.Summary
	if sum.TotalTokens > 0 {
		v.CacheShare = usagereport.FormatPct(float64(sum.CacheReadTokens) / float64(sum.TotalTokens))
	} else {
		v.CacheShare = "0.0%"
	}
	v.MembersDelta = delta(sum.ActiveMembers, sum.PrevActiveMembers, s.Previous.Label)
	if sum.PrevActiveKeys == nil {
		v.KeysDelta = "Not recorded in " + s.Previous.Label
	} else {
		v.KeysDelta = delta(sum.ActiveKeys, *sum.PrevActiveKeys, s.Previous.Label)
	}
	switch {
	case !s.Reliability.PrevRecorded:
		v.ErrorDelta = "Not recorded in " + s.Previous.Label
	case sum.ErrorRate != nil && sum.PrevErrorRate != nil:
		pts := (*sum.ErrorRate - *sum.PrevErrorRate) * 100
		dir := "▲"
		if pts < 0 {
			dir, pts = "▼", -pts
		}
		v.ErrorDelta = fmt.Sprintf("%s %.2f pt from %s", dir, pts, usagereport.FormatPct(*sum.PrevErrorRate))
	}
	if sum.BusiestDay != nil {
		if d, err := time.Parse("2006-01-02", sum.BusiestDay.Date); err == nil {
			v.PeakLabel = d.Format("2 Jan")
		}
	}
	v.Chart = dailyChart(s)
	var idle []string
	for _, t := range s.Teams.Idle {
		idle = append(idle, t.Name)
		v.IdleRoster += t.Roster
	}
	v.IdleNames = strings.Join(idle, ", ")
	var errs []string
	for _, e := range s.Reliability.Errors {
		errs = append(errs, strings.ReplaceAll(e.Class, "_", " ")+" "+usagereport.FormatInt(e.Count))
	}
	v.ErrorList = strings.Join(errs, " · ")
	if s.Routing != nil {
		var names, shares []string
		for _, t := range s.Routing.Tiers {
			names = append(names, t.Tier)
			shares = append(shares, usagereport.FormatPct(t.Share))
		}
		v.TierNames = strings.Join(names, " / ")
		v.TierShares = strings.Join(shares, " / ")
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func delta(cur, prev int64, prevLabel string) string {
	switch {
	case prev == 0:
		return "None in " + prevLabel
	case cur > prev:
		return fmt.Sprintf("▲ %d from %d", cur-prev, prev)
	case cur < prev:
		return fmt.Sprintf("▼ %d from %d", prev-cur, prev)
	default:
		return "Same as " + prevLabel
	}
}

// dailyChart draws the month's daily cost as bars with the previous month's
// daily average as a dashed line. Every value written is a number or a date
// the snapshot carries, so the markup is safe to mark as HTML.
func dailyChart(s *usagereport.Snapshot) template.HTML {
	const w, h, left, bottom, top = 802.0, 190.0, 56.0, 22.0, 16.0
	pts := s.Daily.Points
	if len(pts) == 0 {
		return ""
	}
	maxV := 0.0
	vals := make([]float64, len(pts))
	for i, p := range pts {
		vals[i], _ = p.CostUSD.Float64()
		maxV = math.Max(maxV, vals[i])
	}
	avg, _ := s.Daily.PrevDailyAvgUSD.Float64()
	if s.Daily.PrevMonthHasUsage {
		maxV = math.Max(maxV, avg)
	}
	scale := niceCeil(maxV)
	y := func(v float64) float64 { return top + (h-bottom-top)*(1-v/scale) }
	step := (w - left) / float64(len(pts))
	bw := math.Max(step-4, 1)
	var b strings.Builder
	fmt.Fprintf(&b, `<svg width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f" role="img" aria-label="Daily usage cost, %s">`, w, h, w, h, template.HTMLEscapeString(s.Period.Label))
	for i := 0; i <= 4; i++ {
		t := scale * float64(i) / 4
		fmt.Fprintf(&b, `<line x1="%.0f" x2="%.0f" y1="%.1f" y2="%.1f" stroke="#e7e4e1" stroke-width="1"/>`, left, w, y(t), y(t))
		fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" text-anchor="end" font-size="10.5" fill="#575552">%s</text>`, left-6, y(t)+4,
			template.HTMLEscapeString(strings.TrimSuffix(usagereport.FormatUSD(decimal.NewFromFloat(t).Round(0)), ".00")))
	}
	peak := 0
	for i, v := range vals {
		if v > vals[peak] {
			peak = i
		}
		x := left + float64(i)*step + 2
		bh := y(0) - y(v)
		r := math.Min(4, bh)
		day, _ := time.Parse("2006-01-02", pts[i].Date)
		label := fmt.Sprintf("%s · %s · %s requests", day.Format("Mon 2 Jan"), usagereport.FormatUSD(pts[i].CostUSD), usagereport.FormatInt(pts[i].Requests))
		if bh > 0 {
			fmt.Fprintf(&b, `<path d="M%.1f,%.1f V%.1f q0,-%.1f %.1f,-%.1f H%.1f q%.1f,0 %.1f,%.1f V%.1f Z" fill="#b83e00"><title>%s</title></path>`,
				x, y(0), y(v)+r, r, r, r, x+bw-r, r, r, r, y(0), template.HTMLEscapeString(label))
		}
		if i%7 == 0 || i == len(vals)-1 {
			fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" text-anchor="middle" font-size="10.5" fill="#575552">%d</text>`, x+bw/2, h-6, day.Day())
		}
	}
	if s.Daily.PrevMonthHasUsage {
		fmt.Fprintf(&b, `<line x1="%.0f" x2="%.0f" y1="%.1f" y2="%.1f" stroke="#575552" stroke-width="1.5" stroke-dasharray="4 3"/>`, left, w, y(avg), y(avg))
	}
	if vals[peak] > 0 {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" font-size="10.5" fill="#0b0b0b" font-weight="600">%s</text>`,
			left+float64(peak)*step+step/2, y(vals[peak])-5,
			template.HTMLEscapeString(strings.TrimSuffix(usagereport.FormatUSD(pts[peak].CostUSD.Round(0)), ".00")))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String()) //nolint:gosec // numbers and escaped labels only
}

// niceCeil rounds a maximum up to 1, 2, 2.5 or 5 times a power of ten, so the
// four grid steps land on round values.
func niceCeil(v float64) float64 {
	if v <= 0 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 2.5, 4, 5, 10} {
		if v <= m*p {
			return m * p
		}
	}
	return 10 * p
}
