// Package focus renders Tokamak usage in the FinOps Open Cost and Usage
// Specification (FOCUS) shape, so a FinOps team pulls Tokamak spend into the
// tooling they already run against their cloud bills with no adapter.
//
// FOCUS is the FinOps Foundation's open billing-data specification
// (https://focus.finops.org). The Tokenomics Foundation names it as the
// substrate its AI cost telemetry will build on, so this is also the shape our
// telemetry should already have. The dataset here follows the 1.2 column
// vocabulary: every column a consumer's FOCUS tooling expects to find is
// present with the spec's name and type; Tokamak-specific detail rides in the
// spec's `x_` extension columns and in Tags.
//
// One row per (charge day, billing account, sub-account, api key, model,
// provider), read from the daily rollups. Amounts are decimal strings, never
// floats. Times are RFC 3339 in UTC.
//
// Until billing is enforced for an organization, BilledCost, EffectiveCost,
// ContractedCost and ListCost are all the platform's price charged
// (estimated_cost_usd): there are no discounts, credits or commitments to make
// them differ, and reporting one figure four times is the spec's way of saying
// so.
package focus

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Constants the spec fixes or Tokamak fixes for itself.
const (
	ChargeCategoryUsage      = "Usage"
	ChargeFrequencyUsage     = "Usage-Based"
	PricingCategoryStandard  = "Standard"
	ServiceCategoryAI        = "AI and Machine Learning"
	ServiceSubcategoryGenAI  = "Generative AI"
	ServiceName              = "Tokamak Inference"
	ProviderName             = "Tokamak"
	InvoiceIssuerName        = "Tokamak"
	ResourceTypeModel        = "Model"
	ConsumedUnitTokens       = "Tokens"
	PricingUnitTokens        = "Tokens"
	Currency                 = "USD"
	unattributedSubAccountID = ""
)

// Input is one aggregated usage line from the daily rollups plus the names the
// caller resolved for it. Zero ids mean "unattributed".
type Input struct {
	Day time.Time

	OrganizationID       int64
	OrganizationPublicID string
	OrganizationName     string

	TeamID   int64
	TeamName string

	APIKeyID string // "" when unattributed
	Model    string
	Provider string
	Source   string

	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	RequestCount     int64
	PriceCharged     decimal.Decimal
	// ProviderCost is the cost to serve when known (nil when the deployment
	// does not carry the column yet, or the model is unpriced).
	ProviderCost *decimal.Decimal
}

// Row is one FOCUS 1.2 record. Field order is column order in the CSV; JSON
// names are the spec's column names.
type Row struct {
	BillingAccountId    string `json:"BillingAccountId"`
	BillingAccountName  string `json:"BillingAccountName"`
	BillingAccountType  string `json:"BillingAccountType"`
	BillingCurrency     string `json:"BillingCurrency"`
	BillingPeriodStart  string `json:"BillingPeriodStart"`
	BillingPeriodEnd    string `json:"BillingPeriodEnd"`
	BilledCost          string `json:"BilledCost"`
	EffectiveCost       string `json:"EffectiveCost"`
	ListCost            string `json:"ListCost"`
	ContractedCost      string `json:"ContractedCost"`
	ChargeCategory      string `json:"ChargeCategory"`
	ChargeClass         string `json:"ChargeClass"`
	ChargeDescription   string `json:"ChargeDescription"`
	ChargeFrequency     string `json:"ChargeFrequency"`
	ChargePeriodStart   string `json:"ChargePeriodStart"`
	ChargePeriodEnd     string `json:"ChargePeriodEnd"`
	ConsumedQuantity    string `json:"ConsumedQuantity"`
	ConsumedUnit        string `json:"ConsumedUnit"`
	PricingQuantity     string `json:"PricingQuantity"`
	PricingUnit         string `json:"PricingUnit"`
	PricingCategory     string `json:"PricingCategory"`
	PricingCurrency     string `json:"PricingCurrency"`
	ListUnitPrice       string `json:"ListUnitPrice"`
	ContractedUnitPrice string `json:"ContractedUnitPrice"`
	ProviderName        string `json:"ProviderName"`
	PublisherName       string `json:"PublisherName"`
	InvoiceIssuerName   string `json:"InvoiceIssuerName"`
	ServiceCategory     string `json:"ServiceCategory"`
	ServiceSubcategory  string `json:"ServiceSubcategory"`
	ServiceName         string `json:"ServiceName"`
	ResourceId          string `json:"ResourceId"`
	ResourceName        string `json:"ResourceName"`
	ResourceType        string `json:"ResourceType"`
	SubAccountId        string `json:"SubAccountId"`
	SubAccountName      string `json:"SubAccountName"`
	SubAccountType      string `json:"SubAccountType"`
	RegionId            string `json:"RegionId"`
	RegionName          string `json:"RegionName"`
	SkuId               string `json:"SkuId"`
	SkuPriceId          string `json:"SkuPriceId"`
	Tags                string `json:"Tags"`

	// Tokamak extensions, prefixed as the spec requires.
	XPromptTokens     string `json:"x_PromptTokens"`
	XCompletionTokens string `json:"x_CompletionTokens"`
	XRequestCount     string `json:"x_RequestCount"`
	XApiKeyId         string `json:"x_ApiKeyId"`
	XSource           string `json:"x_Source"`
	XProviderCost     string `json:"x_ProviderCost"`
}

// Columns is the CSV header, in Row field order.
var Columns = []string{
	"BillingAccountId", "BillingAccountName", "BillingAccountType", "BillingCurrency",
	"BillingPeriodStart", "BillingPeriodEnd",
	"BilledCost", "EffectiveCost", "ListCost", "ContractedCost",
	"ChargeCategory", "ChargeClass", "ChargeDescription", "ChargeFrequency",
	"ChargePeriodStart", "ChargePeriodEnd",
	"ConsumedQuantity", "ConsumedUnit", "PricingQuantity", "PricingUnit", "PricingCategory", "PricingCurrency",
	"ListUnitPrice", "ContractedUnitPrice",
	"ProviderName", "PublisherName", "InvoiceIssuerName",
	"ServiceCategory", "ServiceSubcategory", "ServiceName",
	"ResourceId", "ResourceName", "ResourceType",
	"SubAccountId", "SubAccountName", "SubAccountType",
	"RegionId", "RegionName", "SkuId", "SkuPriceId", "Tags",
	"x_PromptTokens", "x_CompletionTokens", "x_RequestCount", "x_ApiKeyId", "x_Source", "x_ProviderCost",
}

// Record renders the row as a CSV record in Columns order.
func (r Row) Record() []string {
	return []string{
		r.BillingAccountId, r.BillingAccountName, r.BillingAccountType, r.BillingCurrency,
		r.BillingPeriodStart, r.BillingPeriodEnd,
		r.BilledCost, r.EffectiveCost, r.ListCost, r.ContractedCost,
		r.ChargeCategory, r.ChargeClass, r.ChargeDescription, r.ChargeFrequency,
		r.ChargePeriodStart, r.ChargePeriodEnd,
		r.ConsumedQuantity, r.ConsumedUnit, r.PricingQuantity, r.PricingUnit, r.PricingCategory, r.PricingCurrency,
		r.ListUnitPrice, r.ContractedUnitPrice,
		r.ProviderName, r.PublisherName, r.InvoiceIssuerName,
		r.ServiceCategory, r.ServiceSubcategory, r.ServiceName,
		r.ResourceId, r.ResourceName, r.ResourceType,
		r.SubAccountId, r.SubAccountName, r.SubAccountType,
		r.RegionId, r.RegionName, r.SkuId, r.SkuPriceId, r.Tags,
		r.XPromptTokens, r.XCompletionTokens, r.XRequestCount, r.XApiKeyId, r.XSource, r.XProviderCost,
	}
}

// Build maps aggregated inputs to FOCUS rows, sorted by charge period, billing
// account, resource, so a diff between two exports of the same window is
// meaningful.
func Build(inputs []Input) []Row {
	rows := make([]Row, 0, len(inputs))
	for _, in := range inputs {
		rows = append(rows, buildOne(in))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].ChargePeriodStart != rows[j].ChargePeriodStart {
			return rows[i].ChargePeriodStart < rows[j].ChargePeriodStart
		}
		if rows[i].BillingAccountId != rows[j].BillingAccountId {
			return rows[i].BillingAccountId < rows[j].BillingAccountId
		}
		if rows[i].SubAccountId != rows[j].SubAccountId {
			return rows[i].SubAccountId < rows[j].SubAccountId
		}
		if rows[i].ResourceId != rows[j].ResourceId {
			return rows[i].ResourceId < rows[j].ResourceId
		}
		return rows[i].XApiKeyId < rows[j].XApiKeyId
	})
	return rows
}

func buildOne(in Input) Row {
	day := in.Day.UTC().Truncate(24 * time.Hour)
	dayEnd := day.Add(24 * time.Hour)
	monthStart := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)

	cost := in.PriceCharged.String()
	unitPrice := ""
	if in.TotalTokens > 0 {
		unitPrice = in.PriceCharged.Div(decimal.NewFromInt(in.TotalTokens)).Round(12).String()
	}

	accountID := in.OrganizationPublicID
	accountName := in.OrganizationName
	accountType := "Organization"
	if in.OrganizationID == 0 || accountID == "" {
		accountID = "unattributed"
		accountName = "Unattributed (no organization)"
		accountType = "Unattributed"
	}

	subID, subName, subType := unattributedSubAccountID, "", ""
	if in.TeamID > 0 {
		subID = fmt.Sprintf("team_%d", in.TeamID)
		subName = in.TeamName
		subType = "Team"
	}

	tags := map[string]string{"provider": in.Provider}
	if in.TeamID > 0 {
		tags["team_id"] = fmt.Sprintf("%d", in.TeamID)
	}
	if in.APIKeyID != "" {
		tags["api_key_id"] = in.APIKeyID
	}
	if in.Source != "" {
		tags["source"] = in.Source
	}
	tagsJSON, _ := json.Marshal(tags)

	providerCost := ""
	if in.ProviderCost != nil {
		providerCost = in.ProviderCost.String()
	}

	return Row{
		BillingAccountId:    accountID,
		BillingAccountName:  accountName,
		BillingAccountType:  accountType,
		BillingCurrency:     Currency,
		BillingPeriodStart:  monthStart.Format(time.RFC3339),
		BillingPeriodEnd:    monthEnd.Format(time.RFC3339),
		BilledCost:          cost,
		EffectiveCost:       cost,
		ListCost:            cost,
		ContractedCost:      cost,
		ChargeCategory:      ChargeCategoryUsage,
		ChargeClass:         "",
		ChargeDescription:   fmt.Sprintf("Inference tokens, %s via %s", in.Model, in.Provider),
		ChargeFrequency:     ChargeFrequencyUsage,
		ChargePeriodStart:   day.Format(time.RFC3339),
		ChargePeriodEnd:     dayEnd.Format(time.RFC3339),
		ConsumedQuantity:    fmt.Sprintf("%d", in.TotalTokens),
		ConsumedUnit:        ConsumedUnitTokens,
		PricingQuantity:     fmt.Sprintf("%d", in.TotalTokens),
		PricingUnit:         PricingUnitTokens,
		PricingCategory:     PricingCategoryStandard,
		PricingCurrency:     Currency,
		ListUnitPrice:       unitPrice,
		ContractedUnitPrice: unitPrice,
		ProviderName:        ProviderName,
		PublisherName:       in.Provider,
		InvoiceIssuerName:   InvoiceIssuerName,
		ServiceCategory:     ServiceCategoryAI,
		ServiceSubcategory:  ServiceSubcategoryGenAI,
		ServiceName:         ServiceName,
		ResourceId:          in.Model,
		ResourceName:        in.Model,
		ResourceType:        ResourceTypeModel,
		SubAccountId:        subID,
		SubAccountName:      subName,
		SubAccountType:      subType,
		RegionId:            "",
		RegionName:          "",
		SkuId:               in.Model,
		SkuPriceId:          in.Model + ":" + in.Provider,
		Tags:                string(tagsJSON),
		XPromptTokens:       fmt.Sprintf("%d", in.PromptTokens),
		XCompletionTokens:   fmt.Sprintf("%d", in.CompletionTokens),
		XRequestCount:       fmt.Sprintf("%d", in.RequestCount),
		XApiKeyId:           in.APIKeyID,
		XSource:             in.Source,
		XProviderCost:       providerCost,
	}
}

// WriteCSV writes the header and rows as RFC 4180 CSV.
func WriteCSV(w io.Writer, rows []Row) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(Columns); err != nil {
		return err
	}
	for _, r := range rows {
		if err := cw.Write(r.Record()); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// Filename names a download for a window: tokamak-focus-2026-09-01_2026-09-30.csv.
func Filename(start, end time.Time, ext string) string {
	return fmt.Sprintf("tokamak-focus-%s_%s.%s",
		start.UTC().Format("2006-01-02"),
		end.UTC().Add(-time.Second).Format("2006-01-02"),
		strings.TrimPrefix(ext, "."))
}
