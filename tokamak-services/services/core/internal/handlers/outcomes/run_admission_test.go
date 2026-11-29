package outcomes

import (
	"context"
	"fmt"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"testing"
	"time"
	"tokamak/contract"
	"tokamak/core/internal/domain/outcome"
)

type admissionRepo struct {
	*memRepo
	outcome.RunRepository
	outcome.ExperimentRepository
	run            outcome.Run
	lookups, reads int
}

func (r *admissionRepo) LookupRun(_ context.Context, a outcome.Actor, _ string) (outcome.Run, error) {
	r.lookups++
	if a.OrganizationID != r.run.OrganizationID || a.Namespace() != r.run.ReporterNS {
		return outcome.Run{}, fmt.Errorf("unavailable")
	}
	return r.run, nil
}
func (r *admissionRepo) ReadRun(context.Context, outcome.Actor, string) (outcome.RunReport, error) {
	r.reads++
	return outcome.RunReport{}, fmt.Errorf("aggregation must not run during admission")
}
func (r *admissionRepo) ApprovedModels(context.Context, outcome.Actor, string) ([]string, error) {
	return nil, nil
}
func TestRunAdmissionOwnOpenRunOnlyWithoutAggregation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	id := "448a1b96-e742-4ffc-91fd-d9811333743f"
	for _, tc := range []struct {
		org   int64
		state string
		want  bool
	}{{6, "running", true}, {7, "running", false}, {6, "completed", false}} {
		repo := &admissionRepo{memRepo: &memRepo{}, run: outcome.Run{ID: id, OrganizationID: 6, ReporterNS: "user:42", State: tc.state, StartedAt: time.Now()}}
		route := NewRoute(NewHandler(outcome.NewServiceWith(repo, nil, time.Now)), nil, nil)
		upstream := false
		r := gin.New()
		r.Use(func(c *gin.Context) {
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 42, OrgID: tc.org}})
		})
		r.Use(route.ValidateRun())
		r.POST("/inference", func(c *gin.Context) { upstream = true; c.Status(200) })
		req := httptest.NewRequest("POST", "/inference", nil)
		req.Header.Set("X-Tokamak-Run-Id", id)
		r.ServeHTTP(httptest.NewRecorder(), req)
		if upstream != tc.want || repo.lookups != 1 || repo.reads != 0 {
			t.Fatalf("org=%d state=%s upstream=%v lookups=%d aggregation=%d", tc.org, tc.state, upstream, repo.lookups, repo.reads)
		}
	}
}
