package application

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/serviceaccount"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/capturecap"
)

type fakeServiceAccountRepo struct {
	teamOK  bool
	created *authpostgres.CreateServiceAccountParams
	// orgTeams are the teams of org 1; agents are the live agents GetServiceAccount finds.
	orgTeams []int64
	agents   map[string]serviceaccount.Account
	writes   int
	updated  *authpostgres.ServiceAccountUpdate
}

func (f *fakeServiceAccountRepo) ListServiceAccounts(context.Context, int64) ([]serviceaccount.Account, error) {
	return nil, nil
}
func (f *fakeServiceAccountRepo) GetServiceAccount(_ context.Context, _ int64, id string) (serviceaccount.Account, error) {
	if a, ok := f.agents[id]; ok {
		return a, nil
	}
	return serviceaccount.Account{}, serviceaccount.ErrNotFound
}
func (f *fakeServiceAccountRepo) TeamInOrganization(context.Context, int64, int64) (bool, error) {
	return f.teamOK, nil
}
func (f *fakeServiceAccountRepo) TeamsInOrganization(_ context.Context, _ int64, ids []int64) ([]int64, error) {
	var out []int64
	for _, id := range ids {
		for _, t := range f.orgTeams {
			if id == t {
				out = append(out, id)
			}
		}
	}
	return out, nil
}
func (f *fakeServiceAccountRepo) OrganizationBillingSubject(context.Context, int64) (string, error) {
	return "org_0000000000000001", nil
}
func (f *fakeServiceAccountRepo) CreateServiceAccount(_ context.Context, p authpostgres.CreateServiceAccountParams) (serviceaccount.Account, apikey.Key, error) {
	f.created = &p
	var key apikey.Key
	if p.FirstKey != nil {
		key = *p.FirstKey
	}
	return p.Account, key, nil
}
func (f *fakeServiceAccountRepo) UpdateServiceAccount(_ context.Context, _ int64, _ string, upd authpostgres.ServiceAccountUpdate, _ int64) (serviceaccount.Account, error) {
	f.writes++
	f.updated = &upd
	return serviceaccount.Account{}, nil
}
func (f *fakeServiceAccountRepo) SetServiceAccountDisabled(context.Context, int64, string, bool, int64) (serviceaccount.Account, error) {
	f.writes++
	return serviceaccount.Account{}, nil
}
func (f *fakeServiceAccountRepo) DeleteServiceAccount(context.Context, int64, string, int64) error {
	f.writes++
	return nil
}
func (f *fakeServiceAccountRepo) ListServiceAccountKeys(context.Context, int64) ([]apikey.Key, error) {
	return nil, nil
}
func (f *fakeServiceAccountRepo) CreateServiceAccountKey(_ context.Context, k apikey.Key) (apikey.Key, error) {
	f.writes++
	return k, nil
}
func (f *fakeServiceAccountRepo) RevokeServiceAccountKey(context.Context, int64, string, int64) error {
	f.writes++
	return nil
}
func (f *fakeServiceAccountRepo) ListServiceAccountActivity(context.Context, int64) ([]authpostgres.ServiceAccountEvent, error) {
	return nil, nil
}

func newTestServiceAccountService(repo *fakeServiceAccountRepo) *ServiceAccountService {
	keys := NewAPIKeyService(nil, APIKeyConfig{DefaultTTL: 90 * 24 * time.Hour, MaxTTL: 180 * 24 * time.Hour, KeyPrefix: "sk_test"})
	return NewServiceAccountService(repo, keys)
}

func TestServiceAccountCreate(t *testing.T) {
	repo := &fakeServiceAccountRepo{teamOK: true}
	svc := newTestServiceAccountService(repo)
	out, err := svc.Create(context.Background(), CreateServiceAccountInput{
		OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: " Deploy-Checker ", Description: " checks deploys ",
		TeamID: 3, FirstKeyName: "default", KeyTTL: 400 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	a := repo.created.Account
	if a.Name != "deploy-checker" || a.Description != "checks deploys" || a.TeamID != 3 || a.CreatedBy != 7 ||
		!serviceaccount.ValidPublicID(a.PublicID) {
		t.Fatalf("account = %+v", a)
	}
	k := repo.created.FirstKey
	if k == nil || k.Kind != apikey.KindInference || k.BillingSubjectID != "org_0000000000000001" || k.ActorUserID != 7 ||
		!strings.HasPrefix(out.Secret, "sk_test_") || apikey.Hash(out.Secret) != k.Hash {
		t.Fatalf("first key = %+v secret=%q", k, out.Secret)
	}
	// The agent is the identity: its keys carry no personal-key classification
	// (ck_api_keys_service_inference), so the client is observed, not declared.
	if k.AgentAssigned() || k.AgentLabel != "" || k.AgentID != "" {
		t.Fatalf("agent key is classified: type=%q label=%q id=%q", k.AgentType, k.AgentLabel, k.AgentID)
	}
	// 400 days is clamped to the 180-day ceiling.
	if ttl := time.Until(k.ExpiresAt); ttl > 181*24*time.Hour || ttl < 179*24*time.Hour {
		t.Fatalf("key ttl = %v, want the 180-day ceiling", ttl)
	}
}

func TestServiceAccountCreateRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		in     CreateServiceAccountInput
		teamOK bool
		want   error
	}{
		"bad name":              {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "x"}, true, serviceaccount.ErrInvalidName},
		"unknown capture mode":  {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "bot", CaptureMode: "full"}, true, serviceaccount.ErrInvalidCaptureMode},
		"long purpose":          {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "bot", Description: strings.Repeat("a", 281)}, true, serviceaccount.ErrInvalidDescription},
		"foreign team":          {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "bot", TeamID: 9}, false, serviceaccount.ErrTeamNotInOrg},
		"no actor":              {CreateServiceAccountInput{OrganizationID: 1, Authority: orgAdmin, Name: "bot"}, true, apikey.ErrInvalidRequest},
		"no organization":       {CreateServiceAccountInput{ActorID: 7, Authority: orgAdmin, Name: "bot"}, true, apikey.ErrInvalidRequest},
		"negative team id":      {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "bot", TeamID: -1}, true, serviceaccount.ErrTeamNotInOrg},
		"member, org agent":     {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Name: "bot"}, true, serviceaccount.ErrOrgAgentNotPermitted},
		"team lead, org agent":  {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: teamLead, Name: "bot"}, true, serviceaccount.ErrOrgAgentNotPermitted},
		"team lead, other team": {CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: teamLead, Name: "bot", TeamID: 4}, true, serviceaccount.ErrTeamAgentNotPermitted},
	} {
		repo := &fakeServiceAccountRepo{teamOK: tc.teamOK}
		_, err := newTestServiceAccountService(repo).Create(context.Background(), tc.in)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", name, err, tc.want)
		}
		if repo.created != nil {
			t.Fatalf("%s: nothing may be written on a refusal", name)
		}
	}
}

func TestServiceAccountCreateWithoutKey(t *testing.T) {
	repo := &fakeServiceAccountRepo{teamOK: true}
	out, err := newTestServiceAccountService(repo).Create(context.Background(), CreateServiceAccountInput{
		OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "quiet-bot",
	})
	if err != nil || repo.created.FirstKey != nil || out.Key != nil || out.Secret != "" {
		t.Fatalf("create without key = %+v, %v", out, err)
	}
}

var (
	orgAdmin = serviceaccount.Authority{Organization: true}
	teamLead = serviceaccount.Authority{Teams: map[int64]bool{3: true}}
)

// A team's owner/admin creates agents in that team only.
func TestServiceAccountCreateInOwnTeam(t *testing.T) {
	repo := &fakeServiceAccountRepo{teamOK: true}
	if _, err := newTestServiceAccountService(repo).Create(context.Background(), CreateServiceAccountInput{
		OrganizationID: 1, ActorID: 7, Authority: teamLead, Name: "team-bot", TeamID: 3,
	}); err != nil || repo.created == nil || repo.created.Account.TeamID != 3 {
		t.Fatalf("team lead create in own team = %v (created %v)", err, repo.created)
	}
}

// Authority narrows a caller's team.admin buckets to the active org's teams.
func TestServiceAccountAuthority(t *testing.T) {
	svc := newTestServiceAccountService(&fakeServiceAccountRepo{orgTeams: []int64{3, 5}})
	a, err := svc.Authority(context.Background(), 1, false, []int64{3, 99})
	if err != nil || a.Organization || !a.Teams[3] || a.Teams[99] || len(a.Teams) != 1 {
		t.Fatalf("Authority = %+v, %v; want team 3 only", a, err)
	}
	if a, _ := svc.Authority(context.Background(), 1, true, nil); !a.Organization || !a.CanCreateIn(0) || !a.CanCreateIn(5) {
		t.Fatalf("org admin authority = %+v", a)
	}
	if a, _ := svc.Authority(context.Background(), 1, false, nil); a.Any() {
		t.Fatalf("member authority = %+v, want none", a)
	}
}

// Every write and manager-only read refuses an agent whose owner the caller
// does not reach, before anything is written.
func TestServiceAccountManageFollowsOwner(t *testing.T) {
	const orgAgent, teamAgent, otherAgent = "sa_00000000000000000001", "sa_00000000000000000003", "sa_00000000000000000004"
	repo := &fakeServiceAccountRepo{agents: map[string]serviceaccount.Account{
		orgAgent:   {ID: 1, PublicID: orgAgent, OrganizationID: 1},
		teamAgent:  {ID: 3, PublicID: teamAgent, OrganizationID: 1, TeamID: 3},
		otherAgent: {ID: 4, PublicID: otherAgent, OrganizationID: 1, TeamID: 4},
	}}
	svc := newTestServiceAccountService(repo)
	ctx := context.Background()
	ops := map[string]func(id string, a serviceaccount.Authority) error{
		"update": func(id string, a serviceaccount.Authority) error {
			_, err := svc.Update(ctx, 1, id, 7, a, UpdateServiceAccountInput{ExpectedRevision: 1})
			return err
		},
		"disable": func(id string, a serviceaccount.Authority) error {
			_, err := svc.SetDisabled(ctx, 1, id, true, 7, a)
			return err
		},
		"delete": func(id string, a serviceaccount.Authority) error { return svc.Delete(ctx, 1, id, 7, a) },
		"list keys": func(id string, a serviceaccount.Authority) error {
			_, err := svc.ListKeys(ctx, 1, id, a)
			return err
		},
		"create key": func(id string, a serviceaccount.Authority) error {
			_, _, err := svc.CreateKey(ctx, 1, id, 7, a, "k", 0)
			return err
		},
		"revoke key": func(id string, a serviceaccount.Authority) error { return svc.RevokeKey(ctx, 1, id, "key", 7, a) },
		"activity": func(id string, a serviceaccount.Authority) error {
			_, err := svc.Activity(ctx, 1, id, a)
			return err
		},
	}
	for name, op := range ops {
		for _, tc := range []struct {
			who  string
			a    serviceaccount.Authority
			id   string
			want error
		}{
			{"org admin on org agent", orgAdmin, orgAgent, nil},
			{"org admin on team agent", orgAdmin, teamAgent, nil},
			{"team lead on own team agent", teamLead, teamAgent, nil},
			{"team lead on org agent", teamLead, orgAgent, serviceaccount.ErrOrgAgentNotPermitted},
			{"team lead on other team agent", teamLead, otherAgent, serviceaccount.ErrTeamAgentNotPermitted},
			{"member on team agent", serviceaccount.Authority{}, teamAgent, serviceaccount.ErrTeamAgentNotPermitted},
		} {
			before := repo.writes
			err := op(tc.id, tc.a)
			if tc.want == nil {
				if errors.Is(err, serviceaccount.ErrOrgAgentNotPermitted) || errors.Is(err, serviceaccount.ErrTeamAgentNotPermitted) {
					t.Fatalf("%s: %s refused: %v", name, tc.who, err)
				}
				continue
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s: %s err = %v, want %v", name, tc.who, err, tc.want)
			}
			if repo.writes != before {
				t.Fatalf("%s: %s wrote despite the refusal", name, tc.who)
			}
		}
	}
}

func TestServiceAccountGetRejectsForeignIDs(t *testing.T) {
	svc := newTestServiceAccountService(&fakeServiceAccountRepo{})
	for _, id := range []string{"claude_code", "custom:0123456789abcdef", "usr_1", ""} {
		if _, err := svc.Get(context.Background(), 1, id); !errors.Is(err, serviceaccount.ErrNotFound) {
			t.Fatalf("Get(%q) err = %v", id, err)
		}
	}
}

// An agent's capture ceiling is normalized on the way in: empty is inherit,
// case and spaces are forgiven, anything else is refused before a write.
func TestServiceAccountCaptureMode(t *testing.T) {
	repo := &fakeServiceAccountRepo{teamOK: true}
	svc := newTestServiceAccountService(repo)
	if _, err := svc.Create(context.Background(), CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "quiet-bot"}); err != nil {
		t.Fatal(err)
	}
	if got := repo.created.Account.CaptureMode; got != capturecap.Inherit {
		t.Fatalf("default capture mode = %q, want inherit", got)
	}
	if _, err := svc.Create(context.Background(), CreateServiceAccountInput{OrganizationID: 1, ActorID: 7, Authority: orgAdmin, Name: "payroll-sync", CaptureMode: " OFF "}); err != nil {
		t.Fatal(err)
	}
	if got := repo.created.Account.CaptureMode; got != capturecap.Off {
		t.Fatalf("capture mode = %q, want off", got)
	}

	repo.agents = map[string]serviceaccount.Account{"sa_0123456789abcdef": {PublicID: "sa_0123456789abcdef", TeamID: 3}}
	mode := "metadata_only"
	if _, err := svc.Update(context.Background(), 1, "sa_0123456789abcdef", 7, teamLead, UpdateServiceAccountInput{ExpectedRevision: 1, CaptureMode: &mode}); err != nil {
		t.Fatal(err)
	}
	if repo.updated == nil || repo.updated.CaptureMode == nil || *repo.updated.CaptureMode != capturecap.MetadataOnly {
		t.Fatalf("update = %+v", repo.updated)
	}
	repo.updated, mode = nil, "full"
	if _, err := svc.Update(context.Background(), 1, "sa_0123456789abcdef", 7, teamLead, UpdateServiceAccountInput{ExpectedRevision: 1, CaptureMode: &mode}); !errors.Is(err, serviceaccount.ErrInvalidCaptureMode) || repo.updated != nil {
		t.Fatalf("unknown mode: err = %v, update = %+v", err, repo.updated)
	}
	// Whoever cannot manage the agent cannot change its ceiling either.
	mode = "off"
	if _, err := svc.Update(context.Background(), 1, "sa_0123456789abcdef", 7, serviceaccount.Authority{}, UpdateServiceAccountInput{ExpectedRevision: 1, CaptureMode: &mode}); err == nil || repo.updated != nil {
		t.Fatalf("member update: err = %v, update = %+v", err, repo.updated)
	}
}
