// Package orgcredentials is the HTTP surface of bring your own key
// (domain/orgcredential): an organization's owners and admins manage the
// organization's own provider keys, the models each key serves and the
// internal prices those requests are metered at; any member can see which
// models the org's keys serve; platform admins set the per-org policy.
//
// It reaches providers only through the domain's side-effect-free prober —
// never the inference layer — so it generates nothing and needs no billing
// route classification. Secrets come in on create and rotate and never go out.
package orgcredentials

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/orgcredential"
)

// Handler serves the routes.
type Handler struct {
	svc   *orgcredential.Service
	audit *audit.AdminAuditLogger
}

// NewHandler wires the handler. audit may be nil.
func NewHandler(svc *orgcredential.Service, auditLogger *audit.AdminAuditLogger) *Handler {
	return &Handler{svc: svc, audit: auditLogger}
}

// ── helpers ─────────────────────────────────────────────────────────────────

func orgOf(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

func actorOf(c *gin.Context) *uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		id := uint(ar.Principal.ID)
		return &id
	}
	return nil
}

// decimalSum adds decimal strings for a roll-up.
type decimalSum struct{ d decimal.Decimal }

func (s *decimalSum) add(v string) {
	if x, err := decimal.NewFromString(v); err == nil {
		s.d = s.d.Add(x)
	}
}

func (s decimalSum) String() string { return s.d.StringFixed(2) }

func ok(c *gin.Context, status int, data any) {
	c.JSON(status, gin.H{"data": data})
}

func fail(c *gin.Context, err error) {
	var in *orgcredential.InputError
	switch {
	case errors.As(err, &in):
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "error": in.Message})
	case errors.Is(err, orgcredential.ErrFeatureDisabled):
		c.JSON(http.StatusForbidden, gin.H{"code": "byok_disabled",
			"error": "Bring your own key is not enabled for this organization. Tokamak support can enable it."})
	case errors.Is(err, orgcredential.ErrKindNotAllowed):
		c.JSON(http.StatusForbidden, gin.H{"code": "byok_kind_not_allowed", "error": "This provider is not enabled for the organization."})
	case errors.Is(err, orgcredential.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"code": "not_found", "error": "Provider key not found."})
	case errors.Is(err, orgcredential.ErrKeyRejected):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"code": "key_rejected",
			"error": strings.TrimPrefix(err.Error(), orgcredential.ErrKeyRejected.Error()+": ")})
	case errors.Is(err, orgcredential.ErrEncryptionUnconfigured):
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "byok_encryption_unconfigured",
			"error": "Provider keys cannot be stored: no encryption key is configured for this deployment."})
	default:
		log.Error().Err(err).Str("path", c.FullPath()).Msg("[byok] request failed")
		c.JSON(http.StatusInternalServerError, gin.H{"code": "internal_error", "error": "The request could not be completed."})
	}
}

func bind(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "error": "request body must be valid JSON"})
		return false
	}
	return true
}

// ── DTOs ────────────────────────────────────────────────────────────────────

type settingsDTO struct {
	BYOKEnabled   bool     `json:"byok_enabled"`
	Precedence    string   `json:"precedence"`
	FeeBPS        int      `json:"fee_bps"`
	AllowFallback bool     `json:"allow_fallback"`
	AllowedKinds  []string `json:"allowed_kinds"`
}

func settingsOf(s orgcredential.Settings, enabled bool) settingsDTO {
	kinds := s.AllowedKinds
	if kinds == nil {
		kinds = []string{}
	}
	return settingsDTO{BYOKEnabled: enabled, Precedence: s.Precedence, FeeBPS: s.FeeBPS, AllowFallback: s.AllowFallback, AllowedKinds: kinds}
}

type credentialDTO struct {
	ID              string     `json:"id"`
	Kind            string     `json:"kind"`
	Alias           string     `json:"alias"`
	SecretHint      string     `json:"secret_hint"`
	Status          string     `json:"status"`
	InvalidReason   *string    `json:"invalid_reason"`
	LastErrorCode   *string    `json:"last_error_code"`
	LastErrorAt     *time.Time `json:"last_error_at"`
	LastUsedAt      *time.Time `json:"last_used_at"`
	Pinned          bool       `json:"pinned"`
	SortOrder       int        `json:"sort_order"`
	TemplateVersion *string    `json:"template_version"`
	AccountLabel    *string    `json:"account_label"`
	ModelsEnabled   int        `json:"models_enabled"`
	ModelsTotal     int        `json:"models_total"`
	Requests7d      int64      `json:"requests_7d"`
	CreatedByEmail  string     `json:"created_by_email"`
	CreatedAt       time.Time  `json:"created_at"`
}

func credentialOf(c orgcredential.Credential, enabled, total int, requests int64, createdBy string) credentialDTO {
	return credentialDTO{ID: c.PublicID, Kind: c.Kind, Alias: c.Alias, SecretHint: c.SecretHint, Status: c.Status,
		InvalidReason: c.InvalidReason, LastErrorCode: c.LastErrorCode, LastErrorAt: c.LastErrorAt, LastUsedAt: c.LastUsedAt,
		Pinned: c.Pinned, SortOrder: c.SortOrder, TemplateVersion: c.TemplateVersion, AccountLabel: c.AccountLabel,
		ModelsEnabled: enabled, ModelsTotal: total, Requests7d: requests, CreatedByEmail: createdBy, CreatedAt: c.CreatedAt}
}

type credentialModelDTO struct {
	ModelPublicID   string               `json:"model_public_id"`
	UpstreamModelID string               `json:"upstream_model_id"`
	Enabled         bool                 `json:"enabled"`
	Access          string               `json:"access"`
	AccessDetail    *string              `json:"access_detail"`
	VerifiedAt      *time.Time           `json:"verified_at"`
	Requests7d      int64                `json:"requests_7d"`
	ListPrice       *orgcredential.Price `json:"list_price"`
}

type eventDTO struct {
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"`
	Detail     string    `json:"detail"`
	ActorEmail string    `json:"actor_email"`
}

type templateModelDTO struct {
	ModelPublicID   string `json:"model_public_id"`
	UpstreamModelID string `json:"upstream_model_id"`
	Recommended     bool   `json:"recommended"`
}

type detailDTO struct {
	credentialDTO
	Models            []credentialModelDTO `json:"models"`
	Events            []eventDTO           `json:"events"`
	NewTemplateModels []templateModelDTO   `json:"new_template_models"`
	RotatedAt         *time.Time           `json:"rotated_at"`
	// KeyFingerprint is a short, non-reversible hash of the stored secret: it
	// tells two stored keys apart, and changes on rotation. Never the secret.
	KeyFingerprint string `json:"key_fingerprint"`
}

func detailOf(d *orgcredential.Detail) detailDTO {
	enabled := 0
	models := make([]credentialModelDTO, 0, len(d.Models))
	for _, m := range d.Models {
		if m.Enabled {
			enabled++
		}
		models = append(models, credentialModelDTO{ModelPublicID: m.ModelPublicID, UpstreamModelID: m.UpstreamModelID,
			Enabled: m.Enabled, Access: m.Access, AccessDetail: m.AccessDetail, VerifiedAt: m.VerifiedAt,
			Requests7d: m.Requests7d, ListPrice: m.ListPrice})
	}
	events := make([]eventDTO, 0, len(d.Events))
	for _, e := range d.Events {
		events = append(events, eventDTO{At: e.CreatedAt, Kind: e.Kind, Detail: e.Detail, ActorEmail: e.ActorEmail})
	}
	offer := make([]templateModelDTO, 0, len(d.NewTemplateModels))
	for _, m := range d.NewTemplateModels {
		offer = append(offer, templateModelDTO{ModelPublicID: m.CatalogID, UpstreamModelID: m.Upstream, Recommended: m.Recommended})
	}
	fp := d.Credential.AccountFingerprint
	if len(fp) > 12 {
		fp = fp[:12]
	}
	return detailDTO{credentialDTO: credentialOf(d.Credential, enabled, len(d.Models), d.Requests7d, d.CreatedBy),
		Models: models, Events: events, NewTemplateModels: offer, RotatedAt: d.RotatedAt, KeyFingerprint: fp}
}

type kpisDTO struct {
	WindowDays         int    `json:"window_days"`
	RequestsTotal      int64  `json:"requests_total"`
	RequestsViaKeys    int64  `json:"requests_via_keys"`
	InternalCostUSD    string `json:"internal_cost_usd"`
	ListValueUSD       string `json:"list_value_usd"`
	ChargedUSD         string `json:"charged_usd"`
	FallbackRequests   int64  `json:"fallback_requests"`
	FallbackChargedUSD string `json:"fallback_charged_usd"`
}

type modelInput struct {
	ModelPublicID   string `json:"model_public_id"`
	UpstreamModelID string `json:"upstream_model_id"`
	Enabled         bool   `json:"enabled"`
}

func modelInputs(in []modelInput) []orgcredential.ModelInput {
	if in == nil {
		return nil
	}
	out := make([]orgcredential.ModelInput, 0, len(in))
	for _, m := range in {
		out = append(out, orgcredential.ModelInput{ModelPublicID: m.ModelPublicID, UpstreamModelID: m.UpstreamModelID, Enabled: m.Enabled})
	}
	return out
}

// ── Keys ────────────────────────────────────────────────────────────────────

// List is GET /v1/admin/active-org/provider-credentials.
func (h *Handler) List(c *gin.Context) {
	orgID := orgOf(c)
	res, err := h.svc.List(c.Request.Context(), orgID)
	if err != nil {
		fail(c, err)
		return
	}
	creds := make([]credentialDTO, 0, len(res.Credentials))
	for _, it := range res.Credentials {
		creds = append(creds, credentialOf(it.Credential, it.ModelsEnabled, it.ModelsTotal, it.Requests7d, it.CreatedBy))
	}
	k := res.KPIs
	ok(c, http.StatusOK, gin.H{
		"settings":    settingsOf(res.Settings, true),
		"credentials": creds,
		"kpis": kpisDTO{WindowDays: k.WindowDays, RequestsTotal: k.RequestsTotal, RequestsViaKeys: k.RequestsViaKeys,
			InternalCostUSD: k.InternalCostUSD, ListValueUSD: k.ListValueUSD, ChargedUSD: k.ChargedUSD,
			FallbackRequests: k.FallbackRequests, FallbackChargedUSD: k.FallbackChargedUSD},
	})
}

type discoverRequest struct {
	Kind   string `json:"kind"`
	APIKey string `json:"api_key"`
}

type proposedModelDTO struct {
	ModelPublicID   string               `json:"model_public_id"`
	UpstreamModelID string               `json:"upstream_model_id"`
	Access          string               `json:"access"`
	AccessDetail    string               `json:"access_detail"`
	Recommended     bool                 `json:"recommended"`
	ClaudeTier      string               `json:"claude_tier,omitempty"`
	ListPrice       *orgcredential.Price `json:"list_price"`
}

type probeDTO struct {
	OK           bool   `json:"ok"`
	LatencyMS    int64  `json:"latency_ms"`
	Reason       string `json:"reason"`
	AccountLabel string `json:"account_label"`
	ModelsListed int    `json:"models_listed"`
}

func probeOf(p orgcredential.ProbeResult) probeDTO {
	return probeDTO{OK: p.OK, LatencyMS: p.LatencyMS, Reason: p.Reason, AccountLabel: p.AccountLabel, ModelsListed: len(p.Listed)}
}

// Discover is POST /v1/admin/active-org/provider-credentials/discover: test a
// pasted key and propose the template mapping. Stores nothing.
func (h *Handler) Discover(c *gin.Context) {
	var req discoverRequest
	if !bind(c, &req) {
		return
	}
	d, err := h.svc.Discover(c.Request.Context(), orgOf(c), req.Kind, req.APIKey)
	if err != nil {
		fail(c, err)
		return
	}
	models := make([]proposedModelDTO, 0, len(d.Models))
	for _, m := range d.Models {
		models = append(models, proposedModelDTO{ModelPublicID: m.ModelPublicID, UpstreamModelID: m.UpstreamModelID, Access: m.Access,
			AccessDetail: m.AccessDetail, Recommended: m.Recommended, ClaudeTier: m.ClaudeTier, ListPrice: m.ListPrice})
	}
	ok(c, http.StatusOK, gin.H{"probe": probeOf(d.Probe), "template_version": d.TemplateVersion, "models": models,
		"client_defaults": d.ClientDefaults})
}

type createRequest struct {
	Kind      string       `json:"kind"`
	Alias     string       `json:"alias"`
	APIKey    string       `json:"api_key"`
	Pinned    bool         `json:"pinned"`
	SortOrder *int         `json:"sort_order"`
	Models    []modelInput `json:"models"`
}

// Create is POST /v1/admin/active-org/provider-credentials.
func (h *Handler) Create(c *gin.Context) {
	var req createRequest
	if !bind(c, &req) {
		return
	}
	d, err := h.svc.Create(c.Request.Context(), orgOf(c), actorOf(c), orgcredential.CreateInput{
		Kind: req.Kind, Alias: req.Alias, APIKey: req.APIKey, Pinned: req.Pinned, SortOrder: req.SortOrder, Models: modelInputs(req.Models),
	})
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusCreated, detailOf(d))
}

// Get is GET /v1/admin/active-org/provider-credentials/:credId.
func (h *Handler) Get(c *gin.Context) {
	d, err := h.svc.Detail(c.Request.Context(), orgOf(c), c.Param("credId"))
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, detailOf(d))
}

type updateRequest struct {
	Alias     *string `json:"alias"`
	Status    *string `json:"status"`
	Pinned    *bool   `json:"pinned"`
	SortOrder *int    `json:"sort_order"`
}

// Update is PATCH /v1/admin/active-org/provider-credentials/:credId.
func (h *Handler) Update(c *gin.Context) {
	var req updateRequest
	if !bind(c, &req) {
		return
	}
	d, err := h.svc.Update(c.Request.Context(), orgOf(c), actorOf(c), c.Param("credId"),
		orgcredential.UpdateInput{Alias: req.Alias, Status: req.Status, Pinned: req.Pinned, SortOrder: req.SortOrder})
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, detailOf(d))
}

type rotateRequest struct {
	APIKey string `json:"api_key"`
}

// Rotate is POST /v1/admin/active-org/provider-credentials/:credId/rotate.
func (h *Handler) Rotate(c *gin.Context) {
	var req rotateRequest
	if !bind(c, &req) {
		return
	}
	d, err := h.svc.Rotate(c.Request.Context(), orgOf(c), actorOf(c), c.Param("credId"), req.APIKey)
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, detailOf(d))
}

// Test is POST /v1/admin/active-org/provider-credentials/:credId/test.
func (h *Handler) Test(c *gin.Context) {
	res, err := h.svc.Test(c.Request.Context(), orgOf(c), actorOf(c), c.Param("credId"))
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, gin.H{"ok": res.OK, "latency_ms": res.LatencyMS, "reason": res.Reason, "models_listed": len(res.Listed)})
}

type modelsRequest struct {
	Models []modelInput `json:"models"`
}

// ReplaceModels is PUT /v1/admin/active-org/provider-credentials/:credId/models.
func (h *Handler) ReplaceModels(c *gin.Context) {
	var req modelsRequest
	if !bind(c, &req) {
		return
	}
	if req.Models == nil {
		req.Models = []modelInput{}
	}
	d, err := h.svc.ReplaceModels(c.Request.Context(), orgOf(c), actorOf(c), c.Param("credId"), modelInputs(req.Models))
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, detailOf(d))
}

// Delete is DELETE /v1/admin/active-org/provider-credentials/:credId.
func (h *Handler) Delete(c *gin.Context) {
	if err := h.svc.Delete(c.Request.Context(), orgOf(c), actorOf(c), c.Param("credId")); err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// GetSettings is GET /v1/admin/active-org/provider-credentials/settings.
func (h *Handler) GetSettings(c *gin.Context) {
	st, err := h.svc.Settings(c.Request.Context(), orgOf(c))
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, settingsOf(st, true))
}

type settingsRequest struct {
	Precedence string `json:"precedence"`
}

// UpdateSettings is PUT /v1/admin/active-org/provider-credentials/settings.
func (h *Handler) UpdateSettings(c *gin.Context) {
	var req settingsRequest
	if !bind(c, &req) {
		return
	}
	st, err := h.svc.UpdatePrecedence(c.Request.Context(), orgOf(c), actorOf(c), req.Precedence)
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, settingsOf(st, true))
}

// Templates is GET /v1/admin/active-org/byok-templates.
func (h *Handler) Templates(c *gin.Context) {
	if !h.svc.Enabled(c.Request.Context(), orgOf(c)) {
		fail(c, orgcredential.ErrFeatureDisabled)
		return
	}
	ok(c, http.StatusOK, gin.H{"templates": orgcredential.Templates()})
}

// ── Prices ──────────────────────────────────────────────────────────────────

type servedByDTO struct {
	CredentialID string `json:"credential_id"`
	Alias        string `json:"alias"`
	Kind         string `json:"kind"`
}

type priceRowDTO struct {
	ModelPublicID  string               `json:"model_public_id"`
	ServedBy       []servedByDTO        `json:"served_by"`
	List           *orgcredential.Price `json:"list"`
	Price          *orgcredential.Price `json:"price"`
	Source         string               `json:"source"`
	DiscountBPS    *int                 `json:"discount_bps"`
	Version        string               `json:"version"`
	EffectiveFrom  *time.Time           `json:"effective_from"`
	UpdatedByEmail string               `json:"updated_by_email"`
}

// Prices is GET /v1/admin/active-org/model-prices.
func (h *Handler) Prices(c *gin.Context) {
	rows, kpis, err := h.svc.Prices(c.Request.Context(), orgOf(c))
	if err != nil {
		fail(c, err)
		return
	}
	out := make([]priceRowDTO, 0, len(rows))
	for _, r := range rows {
		sb := make([]servedByDTO, 0, len(r.ServedBy))
		for _, s := range r.ServedBy {
			sb = append(sb, servedByDTO{CredentialID: s.CredentialID, Alias: s.Alias, Kind: s.Kind})
		}
		out = append(out, priceRowDTO{ModelPublicID: r.ModelPublicID, ServedBy: sb, List: r.List, Price: r.Price, Source: r.Source,
			DiscountBPS: r.DiscountBPS, Version: r.Version, EffectiveFrom: r.EffectiveFrom, UpdatedByEmail: r.UpdatedBy})
	}
	ok(c, http.StatusOK, gin.H{"models": out, "kpis": gin.H{"models": kpis.Models, "custom": kpis.Custom, "discounted": kpis.Discounted,
		"internal_cost_usd": kpis.InternalCostUSD, "list_value_usd": kpis.ListValueUSD}})
}

type priceRequest struct {
	ModelPublicID  string `json:"model_public_id"`
	Source         string `json:"source"`
	DiscountBPS    *int   `json:"discount_bps"`
	InputPerM      string `json:"input_per_m"`
	OutputPerM     string `json:"output_per_m"`
	CacheWritePerM string `json:"cache_write_per_m"`
	CacheReadPerM  string `json:"cache_read_per_m"`
}

func (r priceRequest) input() orgcredential.PriceInput {
	return orgcredential.PriceInput{ModelPublicID: strings.TrimSpace(r.ModelPublicID), Source: r.Source, DiscountBPS: r.DiscountBPS,
		Price: orgcredential.Price{InputPerM: r.InputPerM, OutputPerM: r.OutputPerM, CacheWritePerM: r.CacheWritePerM, CacheReadPerM: r.CacheReadPerM}}
}

// PreviewPrice is GET /v1/admin/active-org/model-prices/preview.
func (h *Handler) PreviewPrice(c *gin.Context) {
	req := priceRequest{ModelPublicID: c.Query("model"), Source: c.Query("source"), InputPerM: c.Query("input_per_m"),
		OutputPerM: c.Query("output_per_m"), CacheWritePerM: c.Query("cache_write_per_m"), CacheReadPerM: c.Query("cache_read_per_m")}
	if v := c.Query("discount_bps"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "error": "discount_bps must be an integer"})
			return
		}
		req.DiscountBPS = &n
	}
	p, err := h.svc.PreviewPrice(c.Request.Context(), orgOf(c), req.input())
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, gin.H{"requests_7d": p.Requests7d, "list_value_usd": p.ListValueUSD, "at_price_usd": p.AtPriceUSD, "price": p.Price})
}

// SetPrice is PUT /v1/admin/active-org/model-prices.
func (h *Handler) SetPrice(c *gin.Context) {
	var req priceRequest
	if !bind(c, &req) {
		return
	}
	if err := h.svc.SetPrice(c.Request.Context(), orgOf(c), actorOf(c), req.input()); err != nil {
		fail(c, err)
		return
	}
	h.Prices(c)
}

// ClearPrice is DELETE /v1/admin/active-org/model-prices?model=<id>.
func (h *Handler) ClearPrice(c *gin.Context) {
	if err := h.svc.ClearPrice(c.Request.Context(), orgOf(c), strings.TrimSpace(c.Query("model"))); err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type bulkRequest struct {
	Kind        string `json:"kind"`
	DiscountBPS int    `json:"discount_bps"`
}

// BulkDiscount is POST /v1/admin/active-org/model-prices/bulk-discount.
func (h *Handler) BulkDiscount(c *gin.Context) {
	var req bulkRequest
	if !bind(c, &req) {
		return
	}
	n, err := h.svc.BulkDiscount(c.Request.Context(), orgOf(c), actorOf(c), req.Kind, req.DiscountBPS)
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, gin.H{"updated": n})
}

// ── Usage split ─────────────────────────────────────────────────────────────

// Usage is GET /v1/admin/active-org/byok/usage?days=N.
func (h *Handler) Usage(c *gin.Context) {
	days, _ := strconv.Atoi(c.DefaultQuery("days", "7"))
	u, err := h.svc.Usage(c.Request.Context(), orgOf(c), days)
	if err != nil {
		fail(c, err)
		return
	}
	bySource := make([]gin.H, 0, len(u.BySource))
	for _, s := range u.BySource {
		row := gin.H{"source": s.Source, "requests": s.Requests, "usage_cost_usd": s.UsageCostUSD, "charged_usd": s.ChargedUSD}
		if s.CredentialID != "" {
			row["credential_id"], row["alias"] = s.CredentialID, s.Alias
		}
		bySource = append(bySource, row)
	}
	daily := make([]gin.H, 0, len(u.Daily))
	for _, d := range u.Daily {
		daily = append(daily, gin.H{"date": d.Date, "tokamak_usd": d.TokamakUSD, "org_key_usd": d.OrgKeyUSD, "fallback_usd": d.FallbackUSD})
	}
	models := make([]gin.H, 0, len(u.TopModels))
	for _, m := range u.TopModels {
		models = append(models, gin.H{"model": m.Model, "served_by": m.ServedBy, "requests": m.Requests,
			"list_value_usd": m.ListValueUSD, "usage_cost_usd": m.UsageCostUSD, "charged_usd": m.ChargedUSD})
	}
	t := u.Totals
	ok(c, http.StatusOK, gin.H{
		"window": gin.H{"from": u.From, "to": u.To, "days": u.Days},
		"totals": gin.H{"usage_cost_usd": t.UsageCostUSD, "tokamak_usd": t.TokamakUSD, "via_keys_cost_usd": t.ViaKeysCostUSD,
			"via_keys_list_value_usd": t.ViaKeysListValueUSD, "charged_usd": t.ChargedUSD, "requests_total": t.RequestsTotal,
			"requests_via_keys": t.RequestsViaKeys, "fallback_requests": t.FallbackRequests, "fallback_usd": t.FallbackUSD},
		"by_source":  bySource,
		"daily":      daily,
		"top_models": models,
		"by_member":  membersOf(u.ByMember),
	})
}

func membersOf(lines []orgcredential.MemberLine) []gin.H {
	out := make([]gin.H, 0, len(lines))
	for _, m := range lines {
		row := gin.H{"user_id": m.UserID, "email": m.Email, "requests": m.Requests,
			"via_key_requests": m.ViaKeyRequests, "usage_cost_usd": m.UsageCostUSD}
		if m.PrincipalKind != "" {
			row["name"], row["principal_kind"] = m.Name, m.PrincipalKind
		}
		out = append(out, row)
	}
	return out
}

// ── Members ─────────────────────────────────────────────────────────────────

// MemberModels is GET /v1/me/org-provider-models.
func (h *Handler) MemberModels(c *gin.Context) {
	enabled, st, models, err := h.svc.MemberModels(c.Request.Context(), orgOf(c))
	if err != nil {
		fail(c, err)
		return
	}
	out := make([]gin.H, 0, len(models))
	for _, m := range models {
		row := gin.H{"model_public_id": m.ModelPublicID, "alias": m.Alias, "kind": m.Kind, "status": m.Status, "price": m.Price,
			"falls_back": m.FallsBack}
		if m.ClaudeTier != "" {
			row["claude_tier"] = m.ClaudeTier
		}
		if m.CodexDefault {
			row["codex_default"] = true
		}
		out = append(out, row)
	}
	precedence := st.Precedence
	if !enabled {
		precedence = ""
	}
	ok(c, http.StatusOK, gin.H{"byok_enabled": enabled, "precedence": precedence, "models": out})
}

// ── Platform console ────────────────────────────────────────────────────────

// PlatformOrganizations is GET /v1/admin/byok/organizations.
func (h *Handler) PlatformOrganizations(c *gin.Context) {
	orgs, err := h.svc.PlatformOrganizations(c.Request.Context())
	if err != nil {
		fail(c, err)
		return
	}
	out := make([]gin.H, 0, len(orgs))
	enabled := 0
	var requests int64
	fb := decimalSum{}
	for _, o := range orgs {
		if o.BYOKEnabled {
			enabled++
		}
		requests += o.Requests7d
		fb.add(o.FallbackUSD)
		out = append(out, gin.H{"id": o.OrganizationID, "name": o.Name, "byok_enabled": o.BYOKEnabled, "keys": o.Keys,
			"invalid_keys": o.InvalidKeys, "requests_7d": o.Requests7d, "internal_value_usd": o.InternalValueUSD,
			"fee_bps": o.FeeBPS, "fallback_usd": o.FallbackUSD})
	}
	fallback := fb.String()
	ok(c, http.StatusOK, gin.H{"organizations": out, "kpis": gin.H{"orgs_enabled": enabled, "orgs_total": len(orgs),
		"requests_7d": requests, "fallback_usd": fallback, "fee_revenue_usd": "0.00"}})
}

// BudgetSplit is GET /v1/admin/active-org/byok/budget-usage.
func (h *Handler) BudgetSplit(c *gin.Context) {
	lines, err := h.svc.BudgetSplit(c.Request.Context(), orgOf(c))
	if err != nil {
		fail(c, err)
		return
	}
	out := make([]gin.H, 0, len(lines))
	for _, l := range lines {
		out = append(out, gin.H{"policy_id": l.PolicyID, "window_start": l.WindowStart, "window_end": l.WindowEnd,
			"used_cost_usd": l.UsedCostUSD, "org_key_cost_usd": l.OrgKeyCostUSD, "tokamak_cost_usd": l.TokamakCostUSD})
	}
	ok(c, http.StatusOK, gin.H{"budgets": out})
}

func platformOrgID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "error": "invalid organization id"})
		return 0, false
	}
	return uint(id), true
}

// PlatformGet is GET /v1/admin/organizations/:id/byok.
func (h *Handler) PlatformGet(c *gin.Context) {
	orgID, valid := platformOrgID(c)
	if !valid {
		return
	}
	st, enabled, items, err := h.svc.PlatformSettings(c.Request.Context(), orgID)
	if err != nil {
		fail(c, err)
		return
	}
	creds := make([]credentialDTO, 0, len(items))
	for _, it := range items {
		creds = append(creds, credentialOf(it.Credential, it.ModelsEnabled, it.ModelsTotal, it.Requests7d, ""))
	}
	ok(c, http.StatusOK, gin.H{"settings": settingsOf(st, enabled), "credentials": creds})
}

type platformUpdateRequest struct {
	FeeBPS        *int     `json:"fee_bps"`
	AllowFallback *bool    `json:"allow_fallback"`
	AllowedKinds  []string `json:"allowed_kinds"`
}

// PlatformUpdate is PUT /v1/admin/organizations/:id/byok.
func (h *Handler) PlatformUpdate(c *gin.Context) {
	orgID, valid := platformOrgID(c)
	if !valid {
		return
	}
	var req platformUpdateRequest
	if !bind(c, &req) {
		return
	}
	st, err := h.svc.UpdatePlatform(c.Request.Context(), orgID, actorOf(c), orgcredential.PlatformUpdate{
		FeeBPS: req.FeeBPS, AllowFallback: req.AllowFallback, AllowedKinds: req.AllowedKinds})
	h.auditLog(c, "byok.settings.update", strconv.FormatUint(uint64(orgID), 10), req, err)
	if err != nil {
		fail(c, err)
		return
	}
	ok(c, http.StatusOK, gin.H{"settings": settingsOf(st, h.svc.Enabled(c.Request.Context(), orgID))})
}

// PlatformDelete is DELETE /v1/admin/organizations/:id/byok/credentials/:credId:
// a platform admin removes an organization's stored key, whether or not BYOK
// is still on for it.
func (h *Handler) PlatformDelete(c *gin.Context) {
	orgID, valid := platformOrgID(c)
	if !valid {
		return
	}
	credID := c.Param("credId")
	err := h.svc.Delete(c.Request.Context(), orgID, actorOf(c), credID)
	h.auditLog(c, "byok.credential.delete", strconv.FormatUint(uint64(orgID), 10)+"/"+credID, nil, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *Handler) auditLog(c *gin.Context, action, target string, payload any, err error) {
	if h.audit == nil {
		return
	}
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadRequest
	}
	entry := audit.AdminAuditEntry{Action: action, Resource: "byok", ResourceID: target, Payload: payload,
		StatusCode: status, IPAddress: c.ClientIP(), UserAgent: c.Request.UserAgent(), Error: err}
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		entry.AdminUserID = strconv.FormatInt(int64(ar.Principal.ID), 10)
		entry.AdminEmail = ar.Principal.Email
	}
	h.audit.Log(c.Request.Context(), entry)
}
