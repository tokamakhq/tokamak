package teams

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/team"
)

type directoryStore struct {
	team.Store
	organizationID uint
	teams          []team.Team
}

func (store *directoryStore) ListTeams(_ context.Context, organizationID uint, _ bool) ([]team.Team, error) {
	store.organizationID = organizationID
	return store.teams, nil
}

func (store *directoryStore) ListKinds(context.Context, uint, bool) ([]team.Kind, error) {
	return nil, nil
}

func (store *directoryStore) ListTeamMembersMany(context.Context, []uint) ([]team.MemberView, error) {
	return nil, nil
}

func TestListTeamsConfirmsActiveOrganizationForEveryView(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, view := range []string{"flat", "tree"} {
		for _, empty := range []bool{false, true} {
			t.Run(view+map[bool]string{true: "-empty", false: "-populated"}[empty], func(t *testing.T) {
				store := &directoryStore{}
				if !empty {
					store.teams = []team.Team{{ID: 7, OrganizationID: 42, Name: "Fixture"}}
				}
				handler := NewHandler(team.NewService(store, nil), nil)
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/active-org/teams?view="+view+"&organization_id=99", nil)
				contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: contract.Principal{ID: 3, OrgID: 42}})
				handler.ListTeams(ctx)
				require.Equal(t, http.StatusOK, recorder.Code)
				var response struct {
					OrganizationID uint      `json:"organization_id"`
					Data           []teamDTO `json:"data"`
				}
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				require.Equal(t, uint(42), response.OrganizationID)
				require.Equal(t, uint(42), store.organizationID)
				require.Len(t, response.Data, len(store.teams))
				for _, item := range response.Data {
					require.Equal(t, uint(42), item.OrganizationID)
				}
			})
		}
	}
}
