package organizationinvite

import (
	"context"
	"errors"
	"testing"
	"time"
	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/team"
)

var ctx = context.Background()

type directory struct {
	row                contract.OrgInvite
	created            bool
	accepts, completes int
	completeErr        error
	options            contract.OrgInviteOptions
}

func (d *directory) Create(_ context.Context, org int64, email, role string, by int64, o contract.OrgInviteOptions) (contract.OrgInvite, error) {
	d.created = true
	d.options = o
	return d.row, nil
}
func (d *directory) List(context.Context, int64) ([]contract.OrgInvite, error)  { return nil, nil }
func (d *directory) Revoke(context.Context, int64, string) error                { return nil }
func (d *directory) Lookup(context.Context, string) (contract.OrgInvite, error) { return d.row, nil }
func (d *directory) Accept(_ context.Context, _, _ string, id int64) (contract.OrgInvite, error) {
	d.accepts++
	d.row.UsedAt = "used"
	d.row.AcceptedByUserID = &id
	return d.row, nil
}
func (d *directory) Complete(context.Context, string, int64) error {
	d.completes++
	if d.completeErr != nil {
		return d.completeErr
	}
	d.row.AcceptanceCompletedAt = "done"
	return nil
}
func (d *directory) UpdateTeams(_ context.Context, _ int64, _ string, ids []int64) (contract.OrgInvite, error) {
	d.row.TeamIDs = ids
	return d.row, nil
}
func (d *directory) Deliver(context.Context, int64, string) (contract.OrgInvite, error) {
	return d.row, nil
}

type orgs struct {
	org     organization.Organization
	member  *organization.Member
	writes  int
	readErr error
	events  *[]string
}

func (o *orgs) GetOrganizationByID(context.Context, uint) (*organization.Organization, error) {
	return &o.org, o.readErr
}
func (o *orgs) FindUserIDByEmail(context.Context, string) (uint, bool, error) {
	return 8, o.member != nil, o.readErr
}
func (o *orgs) GetMembership(context.Context, uint, uint) (*organization.Member, error) {
	return o.member, o.readErr
}
func (o *orgs) UpsertMemberForOrgID(_ context.Context, org, user uint, role organization.Role) (*organization.Member, error) {
	o.writes++
	*o.events = append(*o.events, "org")
	o.member = &organization.Member{OrganizationID: org, UserID: user, Role: role}
	return o.member, nil
}

type teams struct {
	rows    map[uint]*team.Team
	members map[uint]*team.Member
	writes  int
	failID  uint
	readErr error
	events  *[]string
}

func (t *teams) GetTeam(_ context.Context, org, id uint) (*team.Team, error) {
	if t.readErr != nil {
		return nil, t.readErr
	}
	r := t.rows[id]
	if r == nil || r.OrganizationID != org {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "missing", nil, "dabb973d-fb06-4a50-8863-1ac9f373c8f4")
	}
	return r, nil
}
func (t *teams) Membership(_ context.Context, id, _ uint) (*team.Member, error) {
	return t.members[id], nil
}
func (t *teams) UpsertMember(_ context.Context, _, id, uid uint, role team.Role) (*team.Member, error) {
	if id == t.failID {
		return nil, errors.New("temporary mirror failure")
	}
	t.writes++
	*t.events = append(*t.events, "team")
	m := &team.Member{TeamID: id, UserID: uid, Role: role}
	t.members[id] = m
	return m, nil
}
func fixture() (*Service, *directory, *orgs, *teams, *[]string) {
	events := []string{}
	d := &directory{row: contract.OrgInvite{OrganizationID: 1, Email: "person@example.invalid", Role: "member", TeamIDs: []int64{10, 11}}}
	o := &orgs{org: organization.Organization{ID: 1, Name: "Atlas"}, events: &events}
	t := &teams{rows: map[uint]*team.Team{10: {ID: 10, OrganizationID: 1, Name: "Research"}, 11: {ID: 11, OrganizationID: 1, Name: "Engineering"}}, members: map[uint]*team.Member{}, events: &events}
	return NewService(d, o, t), d, o, t, &events
}
func TestAcceptanceResumesPartialGrantsPreservingRolesAndNeverReplaysCompleted(t *testing.T) {
	s, d, o, tm, events := fixture()
	tm.failID = 11
	if _, err := s.Accept(ctx, "token", "person@example.invalid", 8); err == nil {
		t.Fatal("expected interrupted grant")
	}
	if o.writes != 1 || tm.writes != 1 || d.completes != 0 || len(*events) != 2 || (*events)[0] != "org" {
		t.Fatalf("grant ordering: %v", *events)
	}
	// An administrator changes roles while the recipient retries.
	o.member.Role = organization.RoleAdmin
	tm.members[10].Role = team.RoleOwner
	tm.failID = 0
	result, err := s.Accept(ctx, "token", "person@example.invalid", 8)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Completed || result.Role != "admin" || o.writes != 1 || tm.writes != 2 || tm.members[10].Role != team.RoleOwner {
		t.Fatalf("recovery overwrote grants: %+v", result)
	}
	o.member = nil
	tm.members = map[uint]*team.Member{}
	if _, err := s.Accept(ctx, "token", "person@example.invalid", 8); err != nil {
		t.Fatal(err)
	}
	if o.writes != 1 || tm.writes != 2 || d.completes != 1 {
		t.Fatal("completed token replayed grants")
	}
}
func TestCompletionFailureCanRetryWithoutRepeatingGrants(t *testing.T) {
	s, d, o, tm, _ := fixture()
	d.completeErr = errors.New("auth unavailable")
	if _, err := s.Accept(ctx, "token", "person@example.invalid", 8); err == nil {
		t.Fatal("expected completion failure")
	}
	d.completeErr = nil
	if _, err := s.Accept(ctx, "token", "person@example.invalid", 8); err != nil {
		t.Fatal(err)
	}
	if o.writes != 1 || tm.writes != 2 {
		t.Fatal("repeated grants")
	}
}
func TestRecipientAndTeamBoundariesFailBeforeConsumption(t *testing.T) {
	for _, kind := range []string{"wrong email", "different identity", "cross org", "archived team", "read failure", "unsupported role"} {
		t.Run(kind, func(t *testing.T) {
			s, d, _, tm, _ := fixture()
			email := "person@example.invalid"
			switch kind {
			case "unsupported role":
				d.row.Role = "owner"
			case "wrong email":
				email = "other@example.invalid"
			case "different identity":
				id := int64(99)
				d.row.UsedAt = "used"
				d.row.AcceptedByUserID = &id
			case "cross org":
				tm.rows[10].OrganizationID = 2
			case "archived team":
				now := time.Now()
				tm.rows[10].ArchivedAt = &now
			case "read failure":
				tm.readErr = errors.New("database unavailable")
			}
			if _, err := s.Accept(ctx, "token", email, 8); err == nil {
				t.Fatal("expected refusal")
			}
			if d.accepts != 0 {
				t.Fatal("consumed refused invitation")
			}
		})
	}
}
func TestTeamDisappearingAfterConsumptionIsReported(t *testing.T) {
	s, d, _, tm, _ := fixture()
	id := int64(8)
	d.row.UsedAt = "used"
	d.row.AcceptedByUserID = &id
	delete(tm.rows, 10)
	result, err := s.Accept(ctx, "token", "person@example.invalid", 8)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Completed || len(result.UnavailableTeamIDs) != 1 || result.UnavailableTeamIDs[0] != 10 || tm.writes != 1 {
		t.Fatalf("missing warning: %+v", result)
	}
}
func TestCreationValidatesTeamsAndFailsClosedOnDirectoryReads(t *testing.T) {
	s, d, o, tm, _ := fixture()
	if _, err := s.Create(ctx, 1, "person@example.invalid", "member", 3, []int64{10}); err != nil {
		t.Fatal(err)
	}
	if d.options.OrganizationName != "Atlas" || len(d.options.TeamIDs) != 1 {
		t.Fatal("missing options")
	}
	d.created = false
	tm.rows[10].OrganizationID = 2
	if _, err := s.Create(ctx, 1, "person@example.invalid", "member", 3, []int64{10}); err == nil {
		t.Fatal("cross org allowed")
	}
	if d.created {
		t.Fatal("created invalid invite")
	}
	o.readErr = errors.New("db unavailable")
	if _, err := s.Create(ctx, 1, "person@example.invalid", "member", 3, nil); err == nil {
		t.Fatal("read failed open")
	}
}
