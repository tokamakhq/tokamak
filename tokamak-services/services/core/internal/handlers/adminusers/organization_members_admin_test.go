package adminusers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/organization"
)

func uintPtr(v uint) *uint { return &v }

func (f *orgStoreFake) LockMemberMutation(_ context.Context, orgID, callerID, userID uint) (*organization.MemberMutationRows, error) {
	out := &organization.MemberMutationRows{Caller: f.members[mkey(orgID, callerID)], Target: f.members[mkey(orgID, userID)]}
	if o := f.orgs[orgID]; o != nil && o.OwnerID != nil {
		out.OwnerID = *o.OwnerID
	}
	return out, nil
}

func (f *orgStoreFake) UndoMemberDisable(_ context.Context, orgID, userID uint, at time.Time) (bool, error) {
	m := f.members[mkey(orgID, userID)]
	if m == nil || m.DisabledAt == nil || !m.DisabledAt.Equal(at) {
		return false, nil
	}
	m.DisabledAt, m.DisabledBy = nil, nil
	return true, nil
}

func (f *orgStoreFake) SetMemberDisabled(_ context.Context, orgID, userID uint, disabled bool, by *uint, at time.Time) (bool, error) {
	m := f.members[mkey(orgID, userID)]
	if m == nil || disabled == (m.DisabledAt != nil) {
		return false, nil
	}
	if disabled {
		t := at
		m.DisabledAt, m.DisabledBy = &t, by
	} else {
		m.DisabledAt, m.DisabledBy = nil, nil
	}
	return true, nil
}

func (f *orgStoreFake) ListMemberTeams(context.Context, uint) (map[uint][]organization.MemberTeam, error) {
	if f.memberTeams == nil {
		return map[uint][]organization.MemberTeam{}, nil
	}
	return f.memberTeams, nil
}

// callerCtx is orgCtx acting as a specific user of org 7.
func callerCtx(caller int64, method, body string, params gin.Params) (*gin.Context, *httptest.ResponseRecorder) {
	c, rec := orgCtx(7, method, body, params)
	ar, _ := contract.AuthorizedRequestFromContext(c)
	ar.Principal.ID = caller
	contract.SetAuthorizedRequest(c, ar)
	return c, rec
}

// Roster of org 7: 1 owner, 2 and 3 admins, 4 billing admin, 5 and 6 members.
func seedPeople(store *orgStoreFake) {
	for id, role := range map[uint]organization.Role{
		1: organization.RoleAdmin, 2: organization.RoleAdmin, 3: organization.RoleAdmin,
		4: organization.RoleBillingAdmin, 5: organization.RoleMember, 6: organization.RoleMember,
	} {
		store.members[mkey(7, id)] = &organization.Member{OrganizationID: 7, UserID: id, Role: role, PublicID: "om_" + string(rune('0'+id))}
	}
}

type errorBody struct {
	Code string `json:"code"`
}

func decodeCode(t *testing.T, raw []byte) string {
	t.Helper()
	var b errorBody
	_ = json.Unmarshal(raw, &b)
	return b.Code
}

// The handlers route every member write through authorizeMemberMutation and
// map its refusals to 403 with the typed code.
func TestMemberWritesEnforceThePeopleMatrix(t *testing.T) {
	type call struct {
		name   string
		caller int64
		target string
		run    func(h *AdminOrganizationHandler, c *gin.Context)
		method string
		body   string
		status int
		code   string
	}
	upsert := func(h *AdminOrganizationHandler, c *gin.Context) { h.UpsertActiveOrgMember(c) }
	remove := func(h *AdminOrganizationHandler, c *gin.Context) { h.RemoveActiveOrgMember(c) }
	disable := func(h *AdminOrganizationHandler, c *gin.Context) { h.DisableActiveOrgMember(c) }
	enable := func(h *AdminOrganizationHandler, c *gin.Context) { h.EnableActiveOrgMember(c) }
	for _, tc := range []call{
		{"admin changes an admin", 2, "3", upsert, http.MethodPut, `{"role":"member"}`, http.StatusForbidden, organization.MemberMutationOwnerRequired},
		{"admin promotes to admin", 2, "5", upsert, http.MethodPut, `{"role":"admin"}`, http.StatusForbidden, organization.MemberMutationOwnerRequired},
		{"admin disables an admin", 2, "3", disable, http.MethodPost, "", http.StatusForbidden, organization.MemberMutationOwnerRequired},
		{"admin enables an admin", 2, "3", enable, http.MethodPost, "", http.StatusForbidden, organization.MemberMutationOwnerRequired},
		{"admin removes an admin", 2, "3", remove, http.MethodDelete, "", http.StatusForbidden, organization.MemberMutationOwnerRequired},
		{"admin on self", 2, "2", disable, http.MethodPost, "", http.StatusForbidden, organization.MemberMutationSelf},
		{"member removes a member", 5, "6", remove, http.MethodDelete, "", http.StatusForbidden, organization.MemberMutationAdminRequired},
		{"anyone on the owner", 2, "1", remove, http.MethodDelete, "", http.StatusBadRequest, "8d3f5a27-6b19-4c40-9e28-5a7f1b3c6d92"},
		{"owner changes an admin", 1, "3", upsert, http.MethodPut, `{"role":"member"}`, http.StatusOK, ""},
		{"admin sets billing admin", 2, "5", upsert, http.MethodPut, `{"role":"billing_admin"}`, http.StatusOK, ""},
		{"admin disables a member", 2, "5", disable, http.MethodPost, "", http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store := newHandler()
			seedPeople(store)
			c, rec := callerCtx(tc.caller, tc.method, tc.body, gin.Params{{Key: "user_id", Value: tc.target}})
			tc.run(h, c)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.code != "" {
				if got := decodeCode(t, rec.Body.Bytes()); got != tc.code {
					t.Fatalf("code = %q, want %q", got, tc.code)
				}
			}
		})
	}
}

func TestDisableThenEnableReturnsTheRowState(t *testing.T) {
	h, store := newHandler()
	seedPeople(store)
	c, rec := callerCtx(1, http.MethodPost, "", gin.Params{{Key: "user_id", Value: "5"}})
	h.DisableActiveOrgMember(c)
	var dto organizationMemberDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || dto.DisabledAt == nil {
		t.Fatalf("disable response = %s (err %v), want disabled_at set", rec.Body.String(), err)
	}
	c, rec = callerCtx(1, http.MethodPost, "", gin.Params{{Key: "user_id", Value: "5"}})
	h.EnableActiveOrgMember(c)
	dto = organizationMemberDTO{}
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || dto.DisabledAt != nil {
		t.Fatalf("enable response = %s (err %v), want disabled_at null", rec.Body.String(), err)
	}
}

func TestRosterIncludeTeamsShape(t *testing.T) {
	h, store := newHandler()
	seedPeople(store)
	store.memberTeams = map[uint][]organization.MemberTeam{
		5: {{ID: 11, PublicID: "team_eng", Name: "Engineering", Path: "Engineering"},
			{ID: 12, PublicID: "team_research", Name: "Research", Path: "Engineering / Research"}},
	}
	c, rec := callerCtx(1, http.MethodGet, "", nil)
	c.Request.URL.RawQuery = "include=teams"
	h.ListActiveOrgMembers(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, row := range resp.Data {
		var uid uint
		_ = json.Unmarshal(row["user_id"], &uid)
		raw, ok := row["teams"]
		if !ok {
			t.Fatalf("row %d has no teams key with include=teams", uid)
		}
		if _, ok := row["disabled_at"]; !ok {
			t.Fatalf("row %d has no disabled_at key", uid)
		}
		var teams []map[string]any
		if err := json.Unmarshal(raw, &teams); err != nil {
			t.Fatalf("teams of %d: %v", uid, err)
		}
		switch uid {
		case 5:
			seen++
			if len(teams) != 2 || teams[1]["path"] != "Engineering / Research" || teams[1]["public_id"] != "team_research" ||
				teams[1]["name"] != "Research" || teams[1]["id"] != float64(12) {
				t.Fatalf("teams of member 5 = %v", teams)
			}
		default:
			if teams == nil || len(teams) != 0 {
				t.Fatalf("member %d teams = %s, want []", uid, raw)
			}
		}
	}
	if seen != 1 {
		t.Fatalf("member 5 missing from roster: %s", rec.Body.String())
	}

	// Without include, no teams key at all.
	c, rec = callerCtx(1, http.MethodGet, "", nil)
	h.ListActiveOrgMembers(c)
	resp.Data = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	for _, row := range resp.Data {
		if _, ok := row["teams"]; ok {
			t.Fatalf("teams present without include: %s", rec.Body.String())
		}
	}
}

func rosterIDs(t *testing.T, raw []byte) map[uint]bool {
	t.Helper()
	var resp struct {
		Data []organizationMemberDTO `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	out := map[uint]bool{}
	for _, d := range resp.Data {
		out[d.UserID] = true
	}
	return out
}

// Disabled members are listed for the owner and admins, hidden from others.
func TestRosterHidesDisabledMembersFromNonAdmins(t *testing.T) {
	h, store := newHandler()
	seedPeople(store)
	now := time.Now()
	store.members[mkey(7, 6)].DisabledAt = &now
	for caller, visible := range map[int64]bool{1: true, 2: true, 4: false, 5: false} {
		c, rec := callerCtx(caller, http.MethodGet, "", nil)
		h.ListActiveOrgMembers(c)
		if got := rosterIDs(t, rec.Body.Bytes())[6]; got != visible {
			t.Fatalf("caller %d sees disabled member: %v, want %v", caller, got, visible)
		}
	}
}
