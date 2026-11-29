package focus

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func sample() Input {
	return Input{
		Day:                  time.Date(2026, 9, 4, 13, 45, 0, 0, time.UTC),
		OrganizationID:       1,
		OrganizationPublicID: "org_24bb5c1ec00d447a",
		OrganizationName:     "Acme",
		TeamID:               13,
		TeamName:             "Platform",
		APIKeyID:             "f95c13b4-835c-4990-b913-3e3ed0bc5f09",
		Model:                "tokamak-1-preview",
		Provider:             "Tokamak-1-Preview",
		Source:               "proxy",
		PromptTokens:         7429745,
		CompletionTokens:     284256,
		TotalTokens:          7714001,
		RequestCount:         481,
		PriceCharged:         decimal.RequireFromString("18.270562"),
	}
}

// TestBuild_FocusShape pins the columns a FOCUS consumer will key on: the
// charge period is the day, the billing period is its month, costs are the
// price charged four times over, quantities are tokens, and the account and
// sub-account are the organisation and the team.
func TestBuild_FocusShape(t *testing.T) {
	rows := Build([]Input{sample()})
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	r := rows[0]
	checks := map[string][2]string{
		"BillingAccountId":   {r.BillingAccountId, "org_24bb5c1ec00d447a"},
		"BillingAccountName": {r.BillingAccountName, "Acme"},
		"BillingPeriodStart": {r.BillingPeriodStart, "2026-09-01T00:00:00Z"},
		"BillingPeriodEnd":   {r.BillingPeriodEnd, "2026-10-01T00:00:00Z"},
		"ChargePeriodStart":  {r.ChargePeriodStart, "2026-09-04T00:00:00Z"},
		"ChargePeriodEnd":    {r.ChargePeriodEnd, "2026-09-05T00:00:00Z"},
		"BilledCost":         {r.BilledCost, "18.270562"},
		"EffectiveCost":      {r.EffectiveCost, "18.270562"},
		"ListCost":           {r.ListCost, "18.270562"},
		"ContractedCost":     {r.ContractedCost, "18.270562"},
		"ChargeCategory":     {r.ChargeCategory, "Usage"},
		"ChargeFrequency":    {r.ChargeFrequency, "Usage-Based"},
		"ConsumedQuantity":   {r.ConsumedQuantity, "7714001"},
		"ConsumedUnit":       {r.ConsumedUnit, "Tokens"},
		"PricingCategory":    {r.PricingCategory, "Standard"},
		"ProviderName":       {r.ProviderName, "Tokamak"},
		"PublisherName":      {r.PublisherName, "Tokamak-1-Preview"},
		"ServiceCategory":    {r.ServiceCategory, "AI and Machine Learning"},
		"ServiceName":        {r.ServiceName, "Tokamak Inference"},
		"ResourceId":         {r.ResourceId, "tokamak-1-preview"},
		"ResourceType":       {r.ResourceType, "Model"},
		"SubAccountId":       {r.SubAccountId, "team_13"},
		"SubAccountName":     {r.SubAccountName, "Platform"},
		"SkuPriceId":         {r.SkuPriceId, "tokamak-1-preview:Tokamak-1-Preview"},
		"x_RequestCount":     {r.XRequestCount, "481"},
		"x_ProviderCost":     {r.XProviderCost, ""},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", name, c[0], c[1])
		}
	}
	// Unit price is cost ÷ tokens, exact to 12 places, never a float.
	if !strings.HasPrefix(r.ListUnitPrice, "0.00000236849") {
		t.Errorf("ListUnitPrice = %q", r.ListUnitPrice)
	}
	var tags map[string]string
	if err := json.Unmarshal([]byte(r.Tags), &tags); err != nil {
		t.Fatalf("Tags is not a JSON object: %v", err)
	}
	if tags["team_id"] != "13" || tags["api_key_id"] != "f95c13b4-835c-4990-b913-3e3ed0bc5f09" || tags["source"] != "proxy" {
		t.Errorf("tags = %v", tags)
	}
}

func TestBuild_UnattributedAndProviderCost(t *testing.T) {
	in := sample()
	in.OrganizationID, in.OrganizationPublicID, in.OrganizationName = 0, "", ""
	in.TeamID, in.TeamName = 0, ""
	in.APIKeyID = ""
	pc := decimal.RequireFromString("11.5")
	in.ProviderCost = &pc
	in.TotalTokens = 0
	r := Build([]Input{in})[0]
	if r.BillingAccountId != "unattributed" || r.BillingAccountType != "Unattributed" {
		t.Errorf("unattributed account: %q %q", r.BillingAccountId, r.BillingAccountType)
	}
	if r.SubAccountId != "" || r.SubAccountType != "" {
		t.Errorf("no team must leave the sub-account empty: %q %q", r.SubAccountId, r.SubAccountType)
	}
	if r.ListUnitPrice != "" {
		t.Errorf("zero tokens must not divide: %q", r.ListUnitPrice)
	}
	if r.XProviderCost != "11.5" {
		t.Errorf("x_ProviderCost = %q", r.XProviderCost)
	}
	if strings.Contains(r.Tags, "api_key_id") {
		t.Errorf("unattributed key must not appear in tags: %s", r.Tags)
	}
}

func TestWriteCSV_HeaderMatchesRecordAndEscapes(t *testing.T) {
	in := sample()
	in.OrganizationName = `Acme, "Research"`
	var buf bytes.Buffer
	if err := WriteCSV(&buf, Build([]Input{in})); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d", len(lines))
	}
	if got := len(strings.Split(lines[0], ",")); got != len(Columns) {
		t.Errorf("header has %d columns, want %d", got, len(Columns))
	}
	if len(Row{}.Record()) != len(Columns) {
		t.Errorf("Record() has %d fields, Columns has %d", len(Row{}.Record()), len(Columns))
	}
	if !strings.Contains(lines[1], `"Acme, ""Research"""`) {
		t.Errorf("comma and quotes must be escaped per RFC 4180: %s", lines[1])
	}
	if !strings.HasPrefix(lines[0], "BillingAccountId,BillingAccountName,") {
		t.Errorf("header order: %s", lines[0][:60])
	}
}

func TestBuild_SortIsStableByPeriodAccountResource(t *testing.T) {
	a, b := sample(), sample()
	b.Day = a.Day.Add(-48 * time.Hour)
	b.Model = "zeta"
	rows := Build([]Input{a, b})
	if rows[0].ChargePeriodStart >= rows[1].ChargePeriodStart {
		t.Errorf("rows must be ordered by charge period: %s then %s", rows[0].ChargePeriodStart, rows[1].ChargePeriodStart)
	}
}

func TestFilename(t *testing.T) {
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if got := Filename(start, end, ".csv"); got != "tokamak-focus-2026-09-01_2026-09-30.csv" {
		t.Errorf("Filename = %q", got)
	}
}
