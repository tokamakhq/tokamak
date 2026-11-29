package outcomes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/tokenusage"
)

type memRepo struct {
	rows  []*outcome.Outcome
	actor outcome.Actor
}

func (m *memRepo) Upsert(_ context.Context, o *outcome.Outcome) (bool, error) {
	if o.ExternalID != nil {
		for _, r := range m.rows {
			if r.ExternalID != nil && *r.ExternalID == *o.ExternalID && r.Kind == o.Kind && r.OrganizationID == o.OrganizationID {
				o.ID = r.ID
				*r = *o
				return false, nil
			}
		}
	}
	o.ID = int64(len(m.rows) + 1)
	m.rows = append(m.rows, o)
	return true, nil
}
func (m *memRepo) ListByReporter(_ context.Context, actor outcome.Actor, _ outcome.ListQuery) ([]outcome.Outcome, int64, error) {
	m.actor = actor
	out := []outcome.Outcome{}
	for _, r := range m.rows {
		out = append(out, *r)
	}
	return out, int64(len(out)), nil
}
func (m *memRepo) AttributeExecutions(context.Context, int64, []string, time.Time, time.Time) (outcome.Attributed, error) {
	return outcome.Attributed{CostUSD: decimal.RequireFromString("0.5"), Tokens: 1000, Requests: 2}, nil
}
func (m *memRepo) AttributeWindow(context.Context, outcome.Actor, time.Time, time.Time) (outcome.Attributed, error) {
	return outcome.Attributed{}, nil
}
func (m *memRepo) Aggregate(context.Context, tokenusage.AnalyticsScope, time.Time, time.Time) (outcome.Aggregate, error) {
	return outcome.Aggregate{}, nil
}
func (m *memRepo) Recent(context.Context, tokenusage.AnalyticsScope, time.Time, time.Time, int) ([]outcome.Outcome, error) {
	return nil, nil
}

type noSpend struct{}

func (noSpend) GetAnalyticsSummary(context.Context, tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsSummary, error) {
	return &tokenusage.AnalyticsSummary{}, nil
}

func newHandler(repo *memRepo) *Handler {
	return NewHandler(outcome.NewServiceWith(repo, noSpend{}, nil))
}

func request(method, target, body string, principal *contract.Principal) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
		c.Request = httptest.NewRequest(method, target, rd)
		c.Request.Header.Set("Content-Type", "application/json")
	} else {
		c.Request = httptest.NewRequest(method, target, nil)
	}
	if principal != nil {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: *principal})
	}
	return c, rec
}

func keyPrincipal() *contract.Principal {
	return &contract.Principal{ID: 42, OrgID: 6, TeamID: 13, Type: contract.PrincipalAPIKey, APIKeyID: "f95c13b4-835c-4990-b913-3e3ed0bc5f09"}
}

func TestRecord_CreatesThenUpdatesOnExternalID(t *testing.T) {
	repo := &memRepo{}
	h := newHandler(repo)
	body := `{"kind":"pr_merged","source":"github_action","external_id":"github:acme/router#165",
	          "repo":"acme/router","title":"FOCUS export","url":"https://github.com/acme/router/pull/165",
	          "metrics":{"loc_added":1200,"loc_deleted":80},
	          "execution_ids":["6c2f9b84-5d31-4e70-bf16-83a4c9e07d52"]}`

	c, rec := request(http.MethodPost, "/v1/outcomes", body, keyPrincipal())
	h.Record(c)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first report: status %d (%s)", rec.Code, rec.Body.String())
	}
	var got struct {
		Data    outcome.Outcome `json:"data"`
		Created bool            `json:"created"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Created || got.Data.OrganizationID != 6 || got.Data.TeamID == nil || *got.Data.TeamID != 13 ||
		got.Data.APIKeyID == nil || *got.Data.APIKeyID != "f95c13b4-835c-4990-b913-3e3ed0bc5f09" || got.Data.UserID == nil || *got.Data.UserID != 42 {
		t.Errorf("reporter identity must come from the principal: %+v", got.Data)
	}
	if got.Data.Attribution != outcome.AttributionExecutions || got.Data.AttributedCostUSD.String() != "0.5" {
		t.Errorf("attribution: %+v", got.Data)
	}

	c, rec = request(http.MethodPost, "/v1/outcomes", body, keyPrincipal())
	h.Record(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat report must update (200), got %d", rec.Code)
	}
	if len(repo.rows) != 1 {
		t.Errorf("repeat report must not add a row: %d rows", len(repo.rows))
	}
}

func TestRecord_BodyCannotChooseTheOrganization(t *testing.T) {
	repo := &memRepo{}
	h := newHandler(repo)
	c, rec := request(http.MethodPost, "/v1/outcomes", `{"kind":"deploy","organization_id":99,"team_id":77,"user_id":5}`, keyPrincipal())
	h.Record(c)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.rows[0].OrganizationID != 6 || *repo.rows[0].TeamID != 13 || *repo.rows[0].UserID != 42 {
		t.Errorf("body identity fields must be ignored: %+v", repo.rows[0])
	}
}

func TestRecord_Refusals(t *testing.T) {
	h := newHandler(&memRepo{})

	c, rec := request(http.MethodPost, "/v1/outcomes", `{"kind":"deploy"}`, nil)
	h.Record(c)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", rec.Code)
	}

	c, rec = request(http.MethodPost, "/v1/outcomes", `{"kind":"deploy"}`, &contract.Principal{ID: 1, Type: contract.PrincipalUser})
	h.Record(c)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no organization: %d", rec.Code)
	}

	c, rec = request(http.MethodPost, "/v1/outcomes", `{"kind":"Not Valid"}`, keyPrincipal())
	h.Record(c)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "kind") {
		t.Errorf("bad kind: %d %s", rec.Code, rec.Body.String())
	}

	c, rec = request(http.MethodPost, "/v1/outcomes", `{"kind":`, keyPrincipal())
	h.Record(c)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed json: %d", rec.Code)
	}

	c, rec = request(http.MethodPost, "/v1/outcomes", `{"kind":"deploy","title":"`+strings.Repeat("x", maxReportBytes)+`"}`, keyPrincipal())
	h.Record(c)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", rec.Code)
	}
}

func TestList_IsTheReportersOwnRowsWithWindowDefaults(t *testing.T) {
	repo := &memRepo{}
	h := newHandler(repo)
	c, _ := request(http.MethodPost, "/v1/outcomes", `{"kind":"deploy"}`, keyPrincipal())
	h.Record(c)

	c, rec := request(http.MethodGet, "/v1/outcomes?kind=DEPLOY&limit=5&start_date=2026-09-01&end_date=2026-09-05", "", keyPrincipal())
	h.List(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.actor.APIKeyID != "f95c13b4-835c-4990-b913-3e3ed0bc5f09" || repo.actor.OrganizationID != 6 {
		t.Errorf("list must be scoped to the reporter: %+v", repo.actor)
	}
	var page outcome.ListPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Limit != 5 || len(page.Data) != 1 {
		t.Errorf("page: %+v", page)
	}

	c, rec = request(http.MethodGet, "/v1/outcomes?limit=0", "", keyPrincipal())
	h.List(c)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("limit=0: %d", rec.Code)
	}
	c, rec = request(http.MethodGet, "/v1/outcomes?start_date=yesterday", "", keyPrincipal())
	h.List(c)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad date: %d", rec.Code)
	}
}
