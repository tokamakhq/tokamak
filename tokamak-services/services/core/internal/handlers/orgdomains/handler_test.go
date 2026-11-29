package orgdomains

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/orgdomain"
)

type store struct{ rows []orgdomain.Domain }

func (s *store) ListDomains(_ context.Context, org uint) ([]orgdomain.Domain, error) {
	var out []orgdomain.Domain
	for _, d := range s.rows {
		if d.OrganizationID == org {
			out = append(out, d)
		}
	}
	return out, nil
}
func (s *store) GetDomain(_ context.Context, org uint, id string) (*orgdomain.Domain, error) {
	for i := range s.rows {
		if s.rows[i].OrganizationID == org && s.rows[i].PublicID == id {
			d := s.rows[i]
			return &d, nil
		}
	}
	return nil, orgdomain.ErrNotFound
}
func (s *store) CreateDomain(_ context.Context, d *orgdomain.Domain) error {
	d.ID = uint(len(s.rows) + 1)
	s.rows = append(s.rows, *d)
	return nil
}
func (s *store) DomainVerifiedElsewhere(context.Context, string, uint) (bool, error) {
	return false, nil
}
func (s *store) MarkDomainVerified(_ context.Context, id uint, method string, at time.Time) error {
	s.rows[id-1].Status, s.rows[id-1].Method, s.rows[id-1].VerifiedAt = orgdomain.StatusVerified, method, &at
	return nil
}
func (s *store) RecordDomainCheck(_ context.Context, id uint, _ *time.Time, at time.Time, e string, f *time.Time) (bool, error) {
	s.rows[id-1].LastCheckedAt, s.rows[id-1].LastCheckError = &at, e
	return true, nil
}
func (s *store) UnverifyDomain(context.Context, uint, *time.Time, time.Time, string) (bool, error) {
	return true, nil
}
func (s *store) SetDomainAutoJoin(_ context.Context, id uint, on bool) error {
	s.rows[id-1].AutoJoin = on
	return nil
}
func (s *store) WithOrganizationDomainLock(ctx context.Context, _ uint, fn func(context.Context) error) error {
	return fn(ctx)
}
func (s *store) DeleteDomain(_ context.Context, id uint) error {
	s.rows[id-1].OrganizationID = 0
	return nil
}
func (s *store) ListDomainsDueForRecheck(context.Context, time.Time, int) ([]orgdomain.Domain, error) {
	return nil, nil
}

type eligible struct{}

func (eligible) DomainClaimEligible(_ context.Context, id uint) (bool, error) { return id == 1, nil }

type dns map[string][]string

func (d dns) LookupTXT(_ context.Context, name string) ([]string, error) {
	if r, ok := d[strings.TrimSuffix(name, ".")]; ok {
		return r, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func do(t *testing.T, h gin.HandlerFunc, org uint, method, path, body string, params gin.Params) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 3, OrgID: int64(org), Email: "admin@acme.example"}})
	h(c)
	c.Writer.WriteHeaderNow()
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestDomainLifecycleOverHTTP(t *testing.T) {
	records := dns{}
	h := NewHandler(orgdomain.NewService(&store{}, eligible{}, records, time.Hour), nil)

	rec, body := do(t, h.Add, 1, http.MethodPost, "/", `{"domain":"gmail.com"}`, nil)
	if rec.Code != http.StatusBadRequest || body["code"] != "public_email_domain" {
		t.Fatalf("public domain: %d %v", rec.Code, body)
	}
	rec, body = do(t, h.Add, 2, http.MethodPost, "/", `{"domain":"acme.example"}`, nil)
	if rec.Code != http.StatusForbidden || body["code"] != "domain_claim_not_allowed" {
		t.Fatalf("personal org: %d %v", rec.Code, body)
	}
	rec, body = do(t, h.Add, 1, http.MethodPost, "/", `{"domain":"Ops@Acme.Example"}`, nil)
	if rec.Code != http.StatusCreated || body["domain"] != "acme.example" || body["status"] != "pending" ||
		body["record_name"] != "_tokamak-verification.acme.example" || !strings.HasPrefix(body["record_value"].(string), "tokamak-domain-verification=") {
		t.Fatalf("add: %d %v", rec.Code, body)
	}
	id := gin.Params{{Key: "domainId", Value: body["id"].(string)}}
	value := body["record_value"].(string)

	rec, body = do(t, h.Update, 1, http.MethodPatch, "/", `{"auto_join":true}`, id)
	if rec.Code != http.StatusConflict || body["code"] != "domain_not_verified" {
		t.Fatalf("auto-join before verify: %d %v", rec.Code, body)
	}
	rec, body = do(t, h.Verify, 1, http.MethodPost, "/", "", id)
	if rec.Code != http.StatusUnprocessableEntity || body["code"] != "verification_record_not_found" || body["domain"] == nil {
		t.Fatalf("verify without record: %d %v", rec.Code, body)
	}
	if rec, _ := do(t, h.Verify, 7, http.MethodPost, "/", "", id); rec.Code != http.StatusNotFound {
		t.Fatalf("other org verify: %d", rec.Code)
	}

	records["_tokamak-verification.acme.example"] = []string{value}
	rec, body = do(t, h.Verify, 1, http.MethodPost, "/", "", id)
	if rec.Code != http.StatusOK || body["status"] != "verified" {
		t.Fatalf("verify: %d %v", rec.Code, body)
	}
	rec, body = do(t, h.Update, 1, http.MethodPatch, "/", `{"auto_join":true}`, id)
	if rec.Code != http.StatusOK || body["auto_join"] != true {
		t.Fatalf("auto-join: %d %v", rec.Code, body)
	}
	rec, body = do(t, h.List, 1, http.MethodGet, "/", "", nil)
	if rec.Code != http.StatusOK || len(body["domains"].([]any)) != 1 {
		t.Fatalf("list: %d %v", rec.Code, body)
	}
	if rec, _ := do(t, h.Remove, 1, http.MethodDelete, "/", "", id); rec.Code != http.StatusNoContent {
		t.Fatalf("remove: %d", rec.Code)
	}
}
