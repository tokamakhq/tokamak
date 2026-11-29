package organization

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"tokamak/contract/utils/platformerrors"
)

// fakeStore is an in-memory organization.Store for the platform-admin ops.
type fakeStore struct {
	unverifiedDomains map[string]bool
	orgs              map[uint]*Organization
	userByEmail       map[string]uint
	members           map[string]*Member
	usersByDomain     []UserEmail // returned by ListUsersByEmailDomains (backfill)
	nextID            uint
	// slugLookupErr forces GetOrganizationBySlug to fail, so a test can prove
	// the personal-org path does not mint a second org when it cannot tell
	// whether one already exists.
	slugLookupErr error
	// memberUpsertErr forces the owner grant to fail.
	memberUpsertErr error
	// locks counts LockMemberMutation calls; afterLock runs right after one.
	locks     int
	afterLock func()
	// afterSetArchived runs once, immediately after SetOrganizationArchived,
	// so a test can simulate a concurrent request winning the race between the
	// write and the service's re-read.
	afterSetArchived func()
	// getByIDErr makes the next GetOrganizationByID fail once, so a test can
	// interrupt the service exactly at the re-read after a committed write.
	getByIDErr error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		orgs:        map[uint]*Organization{},
		userByEmail: map[string]uint{},
		members:     map[string]*Member{},
		nextID:      100,
	}
}

func mkey(orgID, userID uint) string { return fmt.Sprintf("%d:%d", orgID, userID) }

func (f *fakeStore) GetDefaultOrganization(context.Context) (*Organization, error) {
	for _, o := range f.orgs {
		if o.IsDefault {
			return o, nil
		}
	}
	// Mirror the real repository: a missing default org is a platformerrors
	// NOT_FOUND, which AutoEnrollIfAllowed treats as "nothing to enrol into"
	// rather than a failure. A plain fmt.Errorf here would not exercise that.
	return nil, platformerrors.NewError(context.Background(),
		platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound,
		"default organization not found", nil, "a8be8a41-62c1-49e8-a9b4-e2ab65684815")
}
func (f *fakeStore) ListOrganizations(_ context.Context, includeArchived bool) ([]Organization, error) {
	var out []Organization
	for _, o := range f.orgs {
		if includeArchived || o.ArchivedAt == nil {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (f *fakeStore) ListOrganizationsByEmailDomain(_ context.Context, domain string) ([]Organization, error) {
	var organizations []Organization
	for _, org := range f.orgs {
		if !org.IsArchived() && !IsPersonalOrg(org) && EmailDomainAllowed("test@"+domain, org.AllowedEmailDomains) {
			organizations = append(organizations, *org)
		}
	}
	return organizations, nil
}
func (f *fakeStore) GetOrganizationByID(_ context.Context, id uint) (*Organization, error) {
	if err := f.getByIDErr; err != nil {
		f.getByIDErr = nil
		return nil, err
	}
	return f.orgs[id], nil
}
func (f *fakeStore) GetOrganizationByPublicID(_ context.Context, publicID string) (*Organization, error) {
	for _, o := range f.orgs {
		if o != nil && o.PublicID == publicID {
			return o, nil
		}
	}
	return nil, nil
}
func (f *fakeStore) GetOrganizationBySlug(_ context.Context, slug string) (*Organization, error) {
	if f.slugLookupErr != nil {
		return nil, f.slugLookupErr
	}
	for _, o := range f.orgs {
		if o != nil && o.Slug == slug {
			return o, nil
		}
	}
	return nil, nil
}

// CreateOrganization enforces the UNIQUE slug constraint the real
// organizations table has. The personal-org handshake uses
// that constraint as its idempotency key, so a fake without it would let a
// test pass while production minted two orgs for one intent.
func (f *fakeStore) CreateOrganization(_ context.Context, o *Organization) error {
	for _, existing := range f.orgs {
		if existing != nil && existing.Slug == o.Slug {
			return errDuplicateSlug
		}
	}
	o.ID = f.nextID
	f.nextID++
	cp := *o
	f.orgs[o.ID] = &cp
	return nil
}

var errDuplicateSlug = errors.New("duplicate key value violates unique constraint \"organizations_slug_key\"")

func (f *fakeStore) UpdateOrganizationName(_ context.Context, id uint, name string) error {
	if o := f.orgs[id]; o != nil {
		o.Name = name
	}
	return nil
}
func (f *fakeStore) SetOrganizationArchived(_ context.Context, id uint, archived bool) error {
	o := f.orgs[id]
	if o == nil {
		return nil
	}
	if archived {
		t := time.Now()
		o.ArchivedAt = &t
	} else {
		o.ArchivedAt = nil
	}
	// afterSetArchived lets a test interleave a concurrent mutation between the
	// write and the service's re-read — the window setArchived leaves open by
	// holding no transaction and taking no row lock.
	if f.afterSetArchived != nil {
		hook := f.afterSetArchived
		f.afterSetArchived = nil
		hook()
	}
	return nil
}
func (f *fakeStore) GetUserIDByEmail(_ context.Context, email string) (uint, bool, error) {
	id, ok := f.userByEmail[strings.ToLower(email)]
	return id, ok, nil
}

// The fake models AllowedEmailDomains as the org's verified auto-join
// domains; unverifiedDomains lists names it treats as never verified.
func (f *fakeStore) ListAutoJoinDomains(_ context.Context, orgID uint) ([]string, error) {
	if o := f.orgs[orgID]; o != nil {
		return o.AllowedEmailDomains, nil
	}
	return nil, nil
}
func (f *fakeStore) SetAutoJoinDomains(_ context.Context, orgID uint, domains []string) ([]string, error) {
	var bad []string
	for _, d := range domains {
		if f.unverifiedDomains[d] {
			bad = append(bad, d)
		}
	}
	if len(bad) > 0 {
		return bad, nil
	}
	if o := f.orgs[orgID]; o != nil {
		o.AllowedEmailDomains = domains
	}
	return nil, nil
}
func (f *fakeStore) SetOrganizationInternalModel(_ context.Context, orgID uint, model string) error {
	if o := f.orgs[orgID]; o != nil {
		o.InternalModel = model
	}
	return nil
}
func (f *fakeStore) SetOrganizationOwner(_ context.Context, orgID, ownerUserID uint) error {
	if o := f.orgs[orgID]; o != nil {
		id := ownerUserID
		o.OwnerID = &id
	}
	return nil
}
func (f *fakeStore) MergeOrganizationFeatures(ctx context.Context, orgID uint, partial map[string]bool) error {
	if o := f.orgs[orgID]; o != nil {
		merged, err := MergeFeatures(ctx, o.EnabledFeatures, partial)
		if err != nil {
			return err
		}
		o.EnabledFeatures = merged
	}
	return nil
}
func (f *fakeStore) GetMembership(_ context.Context, orgID, userID uint) (*Member, error) {
	return f.members[mkey(orgID, userID)], nil
}
func (f *fakeStore) ListOrganizationsForUser(_ context.Context, userID uint) ([]OrganizationMembershipView, error) {
	var out []OrganizationMembershipView
	for _, m := range f.members {
		if m.UserID != userID {
			continue
		}
		if o := f.orgs[m.OrganizationID]; o != nil && o.ArchivedAt == nil {
			out = append(out, OrganizationMembershipView{Organization: *o, Role: m.Role})
		}
	}
	return out, nil
}
func (f *fakeStore) ListOrganizationMembers(_ context.Context, orgID uint) ([]Member, error) {
	var out []Member
	for _, m := range f.members {
		if m.OrganizationID == orgID {
			out = append(out, *m)
		}
	}
	return out, nil
}
func (f *fakeStore) UpsertOrganizationMember(_ context.Context, m *Member) error {
	if f.memberUpsertErr != nil {
		return f.memberUpsertErr
	}
	cp := *m
	cp.ID = 1
	// Like the real ON CONFLICT, an upsert changes the role only: a
	// disabled member stays disabled.
	if prev := f.members[mkey(m.OrganizationID, m.UserID)]; prev != nil {
		cp.DisabledAt, cp.DisabledBy = prev.DisabledAt, prev.DisabledBy
	}
	f.members[mkey(m.OrganizationID, m.UserID)] = &cp
	return nil
}

func (f *fakeStore) EnrollOrganizationMember(ctx context.Context, member *Member, email string, publish func(context.Context) error) (bool, error) {
	org := f.orgs[member.OrganizationID]
	if org == nil || org.IsArchived() || org.IsPersonal || !EmailDomainAllowed(email, org.AllowedEmailDomains) {
		return false, nil
	}
	if f.members[mkey(member.OrganizationID, member.UserID)] != nil {
		return false, nil
	}
	if err := publish(ctx); err != nil {
		return false, err
	}
	return true, f.UpsertOrganizationMember(ctx, member)
}
func (f *fakeStore) RemoveOrganizationMember(_ context.Context, orgID, userID uint) error {
	delete(f.members, mkey(orgID, userID))
	return nil
}
func (f *fakeStore) ListUsersByEmailDomains(context.Context, []string) ([]UserEmail, error) {
	return f.usersByDomain, nil
}

type fakeSync struct {
	orgs     int
	members  int
	removals int
	roles    []string // RBAC role names reported via MirrorOrgRole, in order
	// disabled records MirrorOrgMemberDisabled states, in order; failNext
	// makes the next mirror call fail.
	disabled []bool
	failNext error
}

func (f *fakeSync) SyncOrganization(context.Context, *Organization) error { f.orgs++; return nil }

// fakeSync also implements RBACMirror: with auth as the single RBAC writer,
// membership facts travel through the mirror port (outbox adapter in prod).
func (f *fakeSync) MirrorOrgRole(_ context.Context, _ uint, _ uint, role string) error {
	f.members++
	f.roles = append(f.roles, role)
	return nil
}

func (f *fakeSync) MirrorOrgRoleRemoval(context.Context, uint, uint) error {
	f.removals++
	return nil
}

func newTestService() (*Service, *fakeStore, *fakeSync) {
	store := newFakeStore()
	sync := &fakeSync{}
	svc := NewService(store, nil)
	svc.SetOrgSync(sync)
	svc.SetRBACMirror(sync)
	return svc, store, sync
}

func TestCreateOrganization(t *testing.T) {
	svc, store, sync := newTestService()
	org, err := svc.CreateOrganization(context.Background(), "Hansung University", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if !strings.HasPrefix(org.PublicID, PublicIDPrefix) {
		t.Fatalf("public id = %q, want %s prefix", org.PublicID, PublicIDPrefix)
	}
	if !strings.HasPrefix(org.Slug, "hansung-university-") {
		t.Fatalf("slug = %q, want hansung-university- prefix", org.Slug)
	}
	if store.orgs[org.ID] == nil {
		t.Fatal("org not persisted")
	}
	if sync.orgs != 1 {
		t.Fatalf("auth sync called %d times, want 1", sync.orgs)
	}
}

func TestCreateOrganization_RequiresName(t *testing.T) {
	svc, _, _ := newTestService()
	if _, err := svc.CreateOrganization(context.Background(), "   ", "", ""); err == nil {
		t.Fatal("expected error for blank name")
	}
}

func TestArchiveDefaultOrgRejected(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[1] = &Organization{ID: 1, Name: "Tokamak", IsDefault: true}
	if _, err := svc.ArchiveOrganization(context.Background(), 1); err == nil {
		t.Fatal("expected the default org to be unarchivable")
	}
	if store.orgs[1].ArchivedAt != nil {
		t.Fatal("default org must not be archived")
	}
}

func TestArchiveAndUnarchive(t *testing.T) {
	svc, store, sync := newTestService()
	store.orgs[7] = &Organization{ID: 7, Name: "Hansung"}
	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if store.orgs[7].ArchivedAt == nil {
		t.Fatal("org should be archived")
	}
	if _, err := svc.UnarchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	if store.orgs[7].ArchivedAt != nil {
		t.Fatal("org should be unarchived")
	}
	if sync.orgs != 2 {
		t.Fatalf("auth sync called %d times, want 2 (archive+unarchive)", sync.orgs)
	}
}

func TestAddOrganizationAdmin(t *testing.T) {
	svc, store, sync := newTestService()
	store.orgs[7] = &Organization{ID: 7, Name: "Hansung"}

	// Unknown email -> not found.
	if _, err := svc.AddOrganizationAdmin(context.Background(), 7, "ghost@example.com", 0); err == nil {
		t.Fatal("expected not-found error for unknown email")
	}

	store.userByEmail["alex@example.com"] = 42
	member, err := svc.AddOrganizationAdmin(context.Background(), 7, "Alex@Example.com", 0)
	if err != nil {
		t.Fatalf("AddOrganizationAdmin: %v", err)
	}
	if member.UserID != 42 || member.Role != RoleAdmin || member.OrganizationID != 7 {
		t.Fatalf("member = %+v, want user 42 admin@org 7", member)
	}
	if sync.members != 1 {
		t.Fatalf("membership sync called %d times, want 1", sync.members)
	}
	// First admin of an empty org becomes the RBAC owner (owner-floor bootstrap).
	if sync.roles[0] != "owner" {
		t.Fatalf("first admin RBAC role = %q, want owner", sync.roles[0])
	}

	// Second admin (org now has a member) gets the plain admin role.
	store.userByEmail["bach@example.com"] = 43
	if _, err := svc.AddOrganizationAdmin(context.Background(), 7, "bach@example.com", 0); err != nil {
		t.Fatalf("AddOrganizationAdmin (second): %v", err)
	}
	if sync.roles[1] != "admin" {
		t.Fatalf("second admin RBAC role = %q, want admin", sync.roles[1])
	}
}

func TestCreateOrganizationForUser(t *testing.T) {
	svc, store, sync := newTestService()

	org, err := svc.CreateOrganizationForUser(context.Background(), "Acme Corp", "", 42)
	if err != nil {
		t.Fatalf("CreateOrganizationForUser: %v", err)
	}
	if store.orgs[org.ID] == nil {
		t.Fatal("org not persisted")
	}
	member := store.members[mkey(org.ID, 42)]
	if member == nil {
		t.Fatal("creator was not added as a member")
	}
	if len(sync.roles) == 0 || sync.roles[len(sync.roles)-1] != "owner" {
		t.Fatalf("creator RBAC role = %v, want the last mirrored role to be owner", sync.roles)
	}
}

func TestCreateOrganizationForUser_RequiresUserID(t *testing.T) {
	svc, _, _ := newTestService()
	if _, err := svc.CreateOrganizationForUser(context.Background(), "Acme Corp", "", 0); err == nil {
		t.Fatal("expected error for missing user id")
	}
}

func TestListOrganizationsForUser(t *testing.T) {
	svc, _, _ := newTestService()

	acme, err := svc.CreateOrganizationForUser(context.Background(), "Acme Corp", "", 42)
	if err != nil {
		t.Fatalf("CreateOrganizationForUser(Acme): %v", err)
	}
	if _, err := svc.CreateOrganizationForUser(context.Background(), "Widgets Inc", "", 99); err != nil {
		t.Fatalf("CreateOrganizationForUser(Widgets): %v", err)
	}
	beta, err := svc.CreateOrganizationForUser(context.Background(), "Beta Org", "", 42)
	if err != nil {
		t.Fatalf("CreateOrganizationForUser(Beta): %v", err)
	}
	if _, err := svc.ArchiveOrganization(context.Background(), beta.ID); err != nil {
		t.Fatalf("ArchiveOrganization(Beta): %v", err)
	}

	orgs, err := svc.ListOrganizationsForUser(context.Background(), 42)
	if err != nil {
		t.Fatalf("ListOrganizationsForUser: %v", err)
	}
	if len(orgs) != 1 || orgs[0].Organization.ID != acme.ID {
		t.Fatalf("orgs = %+v, want only the non-archived Acme org", orgs)
	}
	// organization_members.role is constrained to admin/manager/member — the
	// RBAC "owner" distinction for the org creator lives only in auth's
	// mirror (sync.roles), not in this column. See upsertMemberForOrg's doc
	// comment.
	if orgs[0].Role != RoleAdmin {
		t.Fatalf("role = %q, want admin (owner is RBAC-only, not a membership-row value)", orgs[0].Role)
	}
}

func TestListOrganizationsForUser_RequiresUserID(t *testing.T) {
	svc, _, _ := newTestService()
	if _, err := svc.ListOrganizationsForUser(context.Background(), 0); err == nil {
		t.Fatal("expected error for missing user id")
	}
}

func TestArchiveMissingOrg(t *testing.T) {
	svc, _, _ := newTestService()
	if _, err := svc.ArchiveOrganization(context.Background(), 999); err == nil {
		t.Fatal("expected not-found for missing org")
	}
}

// TestMemberManagementForOrg pins the org-scoped member methods that back the
// Organization Admin surface: an explicit orgID targets that org, and orgID==0
// falls back to the default org.
func TestMemberManagementForOrg(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[1] = &Organization{ID: 1, Name: "Default", IsDefault: true}
	store.orgs[7] = &Organization{ID: 7, Name: "Org7"}

	if _, err := svc.UpsertMemberForOrgID(context.Background(), 7, 42, RoleMember); err != nil {
		t.Fatalf("UpsertMemberForOrgID(7): %v", err)
	}
	if _, err := svc.UpsertMemberForOrgID(context.Background(), 0, 99, RoleAdmin); err != nil {
		t.Fatalf("UpsertMemberForOrgID(0 -> default): %v", err)
	}

	org7, err := svc.ListMembersForOrg(context.Background(), 7)
	if err != nil {
		t.Fatalf("ListMembersForOrg(7): %v", err)
	}
	if len(org7) != 1 || org7[0].UserID != 42 {
		t.Fatalf("org 7 members = %+v, want exactly user 42", org7)
	}

	def, err := svc.ListMembersForOrg(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListMembersForOrg(0 -> default): %v", err)
	}
	if len(def) != 1 || def[0].UserID != 99 {
		t.Fatalf("default-org members = %+v, want exactly user 99", def)
	}

	if err := svc.RemoveMemberForOrg(context.Background(), 7, 42); err != nil {
		t.Fatalf("RemoveMemberForOrg(7,42): %v", err)
	}
	if after, _ := svc.ListMembersForOrg(context.Background(), 7); len(after) != 0 {
		t.Fatalf("org 7 after remove = %+v, want empty", after)
	}
	// Default org membership is untouched by the org-7 removal.
	if after, _ := svc.ListMembersForOrg(context.Background(), 0); len(after) != 1 {
		t.Fatalf("default-org members after org-7 remove = %+v, want user 99 intact", after)
	}
}

// TestAllowedEmailDomainsForOrg pins the org-scoped allow-list read/write that
// backs the Organization Admin settings page, plus domain normalization.
func TestAllowedEmailDomainsForOrg(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[1] = &Organization{ID: 1, Name: "Default", IsDefault: true, AllowedEmailDomains: []string{"default.com"}}
	store.orgs[7] = &Organization{ID: 7, Name: "Org7", AllowedEmailDomains: []string{"org7.com"}}

	if d, err := svc.GetAllowedEmailDomainsForOrg(context.Background(), 7); err != nil || len(d) != 1 || d[0] != "org7.com" {
		t.Fatalf("org7 domains = %v (err %v), want [org7.com]", d, err)
	}
	if d, err := svc.GetAllowedEmailDomainsForOrg(context.Background(), 0); err != nil || len(d) != 1 || d[0] != "default.com" {
		t.Fatalf("default domains = %v (err %v), want [default.com]", d, err)
	}

	// Normalize: lowercase, trim, drop blanks, de-duplicate.
	got, err := svc.UpdateAllowedEmailDomainsForOrg(context.Background(), 7, []string{" Foo.COM ", "foo.com", "bar.io", ""})
	if err != nil {
		t.Fatalf("update domains: %v", err)
	}
	if len(got) != 2 || got[0] != "foo.com" || got[1] != "bar.io" {
		t.Fatalf("normalized = %v, want [foo.com bar.io]", got)
	}

	if d, _ := svc.GetAllowedEmailDomainsForOrg(context.Background(), 7); len(d) != 2 {
		t.Fatalf("auto-join domains after update = %v", d)
	}

	// A domain the org has not verified cannot be switched on here.
	store.unverifiedDomains = map[string]bool{"squatted.com": true}
	if _, err := svc.UpdateAllowedEmailDomainsForOrg(context.Background(), 7, []string{"foo.com", "squatted.com"}); err == nil || !strings.Contains(err.Error(), "squatted.com") {
		t.Fatalf("unverified domain accepted: %v", err)
	}
	if d, _ := svc.GetAllowedEmailDomainsForOrg(context.Background(), 7); len(d) != 2 {
		t.Fatalf("refused update changed domains: %v", d)
	}

	// Reject malformed domains (containing '@' or whitespace).
	if _, err := svc.UpdateAllowedEmailDomainsForOrg(context.Background(), 7, []string{"a@b.com"}); err == nil {
		t.Fatal("expected error for domain containing '@'")
	}
	if _, err := svc.UpdateAllowedEmailDomainsForOrg(context.Background(), 7, []string{"a b.com"}); err == nil {
		t.Fatal("expected error for domain containing a space")
	}
}

// TestBackfillMembersForOrg pins the org-scoped domain backfill: users whose
// email matches the org's allow-list are enrolled into THAT org, idempotently.
func TestBackfillMembersForOrg(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[1] = &Organization{ID: 1, Name: "Default", IsDefault: true}
	store.orgs[7] = &Organization{ID: 7, Name: "Org7", AllowedEmailDomains: []string{"org7.com"}}

	// Default org has no allow-list -> nothing to backfill.
	if n, err := svc.BackfillMembersForOrg(context.Background(), 0); err != nil || n != 0 {
		t.Fatalf("backfill default = %d, %v; want 0, nil", n, err)
	}

	store.usersByDomain = []UserEmail{{UserID: 11, Email: "a@org7.com"}, {UserID: 12, Email: "b@org7.com"}}
	n, err := svc.BackfillMembersForOrg(context.Background(), 7)
	if err != nil {
		t.Fatalf("backfill org7: %v", err)
	}
	if n != 2 {
		t.Fatalf("backfill created %d, want 2", n)
	}
	if members, _ := svc.ListMembersForOrg(context.Background(), 7); len(members) != 2 {
		t.Fatalf("org7 has %d members after backfill, want 2", len(members))
	}
	// Idempotent: existing members are skipped on a re-run.
	if n2, _ := svc.BackfillMembersForOrg(context.Background(), 7); n2 != 0 {
		t.Fatalf("second backfill created %d, want 0 (idempotent)", n2)
	}
}

// ── Org ownership ─────────────────────────────────

// fakeTransferrer records ownership transfers routed to auth's atomic
// transfer-ownership endpoint.
type fakeTransferrer struct {
	calls []struct{ orgID, from, to, grantedBy uint }
	err   error
}

func (f *fakeTransferrer) TransferOrgOwnership(_ context.Context, orgID, fromUserID, toUserID, grantedBy uint) error {
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, struct{ orgID, from, to, grantedBy uint }{orgID, fromUserID, toUserID, grantedBy})
	return nil
}

func TestCreateOrganizationWithOwnerEmailRecordsOwner(t *testing.T) {
	svc, store, sync := newTestService()
	store.userByEmail["founder@example.com"] = 77

	org, err := svc.CreateOrganization(context.Background(), "Owned Org", "", "founder@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if org.OwnerID == nil || *org.OwnerID != 77 {
		t.Fatalf("owner id = %#v, want 77", org.OwnerID)
	}
	if stored := store.orgs[org.ID]; stored == nil || stored.OwnerID == nil || *stored.OwnerID != 77 {
		t.Fatalf("owner not persisted: %#v", stored)
	}
	// The RBAC grant must be `owner`, not `admin` — the membership row carries
	// admin (the roster CHECK), RBAC carries the owner distinction.
	if len(sync.roles) != 1 || sync.roles[0] != "owner" {
		t.Fatalf("mirrored roles = %#v, want [owner]", sync.roles)
	}
}

// An owner email that matches no account must not leave a live, ownerless org
// behind — under the hard-wall nobody could administer it.
func TestCreateOrganizationWithUnknownOwnerArchivesTheOrg(t *testing.T) {
	svc, store, _ := newTestService()

	if _, err := svc.CreateOrganization(context.Background(), "Doomed Org", "", "ghost@example.com"); err == nil {
		t.Fatal("expected a not-found error for an unknown owner email")
	}
	for _, o := range store.orgs {
		if o.ArchivedAt == nil {
			t.Fatalf("org %q was left live with no owner", o.Name)
		}
	}
}

func TestCreateOrganizationForUserRecordsOwner(t *testing.T) {
	svc, store, _ := newTestService()

	org, err := svc.CreateOrganizationForUser(context.Background(), "Self Serve", "", 42)
	if err != nil {
		t.Fatalf("CreateOrganizationForUser: %v", err)
	}
	if org.OwnerID == nil || *org.OwnerID != 42 {
		t.Fatalf("owner id = %#v, want 42", org.OwnerID)
	}
	if stored := store.orgs[org.ID]; stored.OwnerID == nil || *stored.OwnerID != 42 {
		t.Fatalf("owner not persisted: %#v", stored.OwnerID)
	}
}

// The first admin added to an empty org becomes its owner (the owner floor),
// and owner_id must follow that grant.
func TestAddOrganizationAdminRecordsFirstOwner(t *testing.T) {
	svc, store, _ := newTestService()
	org, err := svc.CreateOrganization(context.Background(), "Empty Org", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	store.userByEmail["first@example.com"] = 11
	store.userByEmail["second@example.com"] = 12

	if _, err := svc.AddOrganizationAdmin(context.Background(), org.ID, "first@example.com", 0); err != nil {
		t.Fatalf("AddOrganizationAdmin: %v", err)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 11 {
		t.Fatalf("owner id after first admin = %#v, want 11", got)
	}
	// A second admin is just an admin — ownership does not move.
	if _, err := svc.AddOrganizationAdmin(context.Background(), org.ID, "second@example.com", 0); err != nil {
		t.Fatalf("AddOrganizationAdmin (second): %v", err)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 11 {
		t.Fatalf("owner id after second admin = %#v, want it to stay 11", got)
	}
}

// Transfer must go through auth's atomic endpoint, never a demote/promote pair
// on the membership outbox — the owner floor rejects the first ordering and the
// second can strand the org with two owners.
func TestSetOrganizationOwnerTransfersThroughAuth(t *testing.T) {
	svc, store, _ := newTestService()
	transfers := &fakeTransferrer{}
	svc.SetOwnershipTransferrer(transfers)
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Handover", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	member, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7)
	if err != nil {
		t.Fatalf("SetOrganizationOwner: %v", err)
	}
	if member.UserID != 2 {
		t.Fatalf("returned member = %d, want the new owner (2)", member.UserID)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 2 {
		t.Fatalf("owner id = %#v, want 2", got)
	}
	if len(transfers.calls) != 1 {
		t.Fatalf("transfer calls = %#v, want exactly one", transfers.calls)
	}
	if c := transfers.calls[0]; c.orgID != org.ID || c.from != 1 || c.to != 2 {
		t.Fatalf("transfer = %#v, want org %d from 1 to 2", c, org.ID)
	}
}

// A member disabled in the organization cannot
// receive its ownership. Refused before anything is written or sent to auth;
// once re-enabled the same transfer goes through.
func TestSetOrganizationOwnerRefusesADisabledMember(t *testing.T) {
	svc, store, _ := newTestService()
	transfers := &fakeTransferrer{}
	svc.SetOwnershipTransferrer(transfers)
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2
	ctx := context.Background()
	org, err := svc.CreateOrganization(ctx, "Handover", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	now := time.Now()
	store.members[mkey(org.ID, 2)] = &Member{OrganizationID: org.ID, UserID: 2, Role: RoleMember, DisabledAt: &now}

	_, err = svc.SetOrganizationOwner(ctx, org.ID, "new@example.com", 7)
	if err == nil || !platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict) {
		t.Fatalf("transfer to a disabled member: err = %v, want a conflict", err)
	}
	if len(transfers.calls) != 0 {
		t.Fatalf("a refused transfer reached auth: %#v", transfers.calls)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 1 {
		t.Fatalf("owner id = %#v, want the incumbent (1)", got)
	}
	if m := store.members[mkey(org.ID, 2)]; m.Role != RoleMember || m.DisabledAt == nil {
		t.Fatalf("refused transfer changed the roster row: %+v", m)
	}

	store.members[mkey(org.ID, 2)].DisabledAt = nil
	if _, err := svc.SetOrganizationOwner(ctx, org.ID, "new@example.com", 7); err != nil {
		t.Fatalf("transfer to the re-enabled member: %v", err)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 2 || len(transfers.calls) != 1 {
		t.Fatalf("owner id = %#v, transfers = %#v; want 2 via one transfer", got, transfers.calls)
	}
}

// The incoming owner must NOT be mirrored as "owner" before the transfer runs.
// The membership mirror is replace-at-scope per principal, so an early owner
// grant installs a SECOND owner; auth's transfer then refuses the hand-over
// ("from_user is not the current owner") and core is left pointing at the
// incumbent while auth has already moved. Found against a live stack.
func TestSetOrganizationOwnerDoesNotPreGrantOwnerBeforeTransfer(t *testing.T) {
	svc, store, sync := newTestService()
	transfers := &fakeTransferrer{}
	svc.SetOwnershipTransferrer(transfers)
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Handover", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	rolesBefore := len(sync.roles)

	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err != nil {
		t.Fatalf("SetOrganizationOwner: %v", err)
	}

	// Nothing at all may be mirrored: the mirror is an async replace-at-scope
	// that lands after the synchronous transfer and would overwrite the owner
	// grant the transfer just made.
	if got := sync.roles[rolesBefore:]; len(got) != 0 {
		t.Fatalf("the hand-over must mirror no role (auth's transfer owns the RBAC half), got %#v", got)
	}
	if len(transfers.calls) != 1 {
		t.Fatalf("the hand-over must go through the atomic transfer, got %#v", transfers.calls)
	}
}

// A failed hand-over must leave BOTH stores on the incumbent: the target holds
// only admin, so nothing has to be undone.
func TestSetOrganizationOwnerLeavesNoSplitStateOnTransferFailure(t *testing.T) {
	svc, store, sync := newTestService()
	svc.SetOwnershipTransferrer(&fakeTransferrer{err: errors.New("auth refused: from_user is not the current owner")})
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Stuck", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	rolesBefore := len(sync.roles)

	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err == nil {
		t.Fatal("expected the transfer failure to surface")
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 1 {
		t.Fatalf("owner id = %#v, want it to stay with the incumbent (1)", got)
	}
	if got := sync.roles[rolesBefore:]; len(got) != 0 {
		t.Fatalf("a failed hand-over must have mirrored nothing, got %#v", got)
	}
	// The roster row created for the failed hand-over is rolled back, so core
	// never shows a member auth has no grant for.
	if _, ok := store.members[mkey(org.ID, 2)]; ok {
		t.Fatal("the roster row must be rolled back when the transfer fails")
	}
}

// Recovering an ORPHANED org (owner account deleted → owner_id NULL) is a plain
// promotion: there is no incumbent to demote, so no transfer is issued.
func TestSetOrganizationOwnerOnOrphanedOrgIssuesNoTransfer(t *testing.T) {
	svc, store, _ := newTestService()
	transfers := &fakeTransferrer{}
	svc.SetOwnershipTransferrer(transfers)
	store.userByEmail["rescuer@example.com"] = 9

	org, err := svc.CreateOrganization(context.Background(), "Orphan", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "rescuer@example.com", 7); err != nil {
		t.Fatalf("SetOrganizationOwner: %v", err)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 9 {
		t.Fatalf("owner id = %#v, want 9", got)
	}
	if len(transfers.calls) != 0 {
		t.Fatalf("expected no transfer for an org with no incumbent, got %#v", transfers.calls)
	}
}

// An existing member whose re-enable is still
// pending in auth (core's row enabled, auth's membership still disabled) is
// named owner; auth refuses (member_disabled). Their roster role is left as
// it was: the promotion is written only after auth accepts.
func TestSetOrganizationOwnerKeepsAnExistingRoleWhenAuthRefuses(t *testing.T) {
	svc, store, _ := newTestService()
	svc.SetOwnershipTransferrer(&fakeTransferrer{err: errors.New("auth returned 409: {\"code\":\"member_disabled\"}")})
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2
	org, err := svc.CreateOrganization(context.Background(), "Pending", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	store.members[mkey(org.ID, 2)] = &Member{OrganizationID: org.ID, UserID: 2, Role: RoleMember, PublicID: "om_pending"}

	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err == nil {
		t.Fatal("expected auth's refusal to surface")
	}
	m := store.members[mkey(org.ID, 2)]
	if m == nil || m.Role != RoleMember {
		t.Fatalf("roster row after the refused transfer = %+v, want role %q kept", m, RoleMember)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 1 {
		t.Fatalf("owner id = %#v, want the incumbent (1)", got)
	}

	// Auth accepts: the existing member is promoted (roster admin) and owns.
	svc.SetOwnershipTransferrer(&fakeTransferrer{})
	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err != nil {
		t.Fatalf("SetOrganizationOwner: %v", err)
	}
	if m := store.members[mkey(org.ID, 2)]; m == nil || m.Role != RoleAdmin {
		t.Fatalf("roster row after the accepted transfer = %+v, want admin", m)
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 2 {
		t.Fatalf("owner id = %#v, want 2", got)
	}
}

// A member disabled in the organization is not
// an organization member for the team ownership check.
func TestIsOrgMemberTreatsADisabledMembershipAsAbsent(t *testing.T) {
	svc, store, _ := newTestService()
	store.userByEmail["old@example.com"] = 1
	org, err := svc.CreateOrganization(context.Background(), "Teams", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	now := time.Now()
	store.members[mkey(org.ID, 2)] = &Member{OrganizationID: org.ID, UserID: 2, Role: RoleMember}
	if in, err := svc.IsOrgMember(context.Background(), org.ID, 2); err != nil || !in {
		t.Fatalf("enabled member: in=%v err=%v", in, err)
	}
	store.members[mkey(org.ID, 2)].DisabledAt = &now
	if in, err := svc.IsOrgMember(context.Background(), org.ID, 2); err != nil || in {
		t.Fatalf("disabled member: in=%v err=%v, want false", in, err)
	}
	if in, err := svc.IsOrgMember(context.Background(), org.ID, 3); err != nil || in {
		t.Fatalf("non-member: in=%v err=%v, want false", in, err)
	}
}

// A failed transfer must not leave core claiming an owner auth never granted.
func TestSetOrganizationOwnerKeepsOwnerIDOnTransferFailure(t *testing.T) {
	svc, store, _ := newTestService()
	svc.SetOwnershipTransferrer(&fakeTransferrer{err: errors.New("auth refused: owner_floor")})
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Stuck", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err == nil {
		t.Fatal("expected the transfer failure to surface")
	}
	if got := store.orgs[org.ID].OwnerID; got == nil || *got != 1 {
		t.Fatalf("owner id = %#v, want it to stay with the incumbent (1)", got)
	}
}

func TestSetOrganizationOwnerRejectsUnknownEmail(t *testing.T) {
	svc, _, _ := newTestService()
	org, err := svc.CreateOrganization(context.Background(), "Org", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "nobody@example.com", 7); err == nil {
		t.Fatal("expected a not-found error for an unknown email")
	}
}

// The RBAC grant must be attributed to the operator performing the transfer,
// not to the incoming owner — otherwise the audit trail reads as the new owner
// promoting themselves, and the whole point of routing platform actions
// through an audited path is knowing who acted.
func TestSetOrganizationOwnerAttributesTheActingOperator(t *testing.T) {
	svc, store, _ := newTestService()
	transfers := &fakeTransferrer{}
	svc.SetOwnershipTransferrer(transfers)
	store.userByEmail["old@example.com"] = 1
	store.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Handover", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	const actingOperator = uint(1234)
	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", actingOperator); err != nil {
		t.Fatalf("SetOrganizationOwner: %v", err)
	}
	if len(transfers.calls) != 1 {
		t.Fatalf("expected one transfer, got %#v", transfers.calls)
	}
	if got := transfers.calls[0].grantedBy; got != actingOperator {
		t.Fatalf("granted_by = %d, want the acting operator %d (not the new owner)", got, actingOperator)
	}
}

// The owner's roster row is not editable through the org-scoped member
// endpoints. Demoting or removing it would leave core's owner_id and the RBAC
// owner grant pointing at someone the roster calls a member, and auth's owner
// floor would refuse the RBAC half — so the two stores would drift. The
// frontend hides the control; this is what makes that non-negotiable.
func TestUpsertMemberForOrgIDRefusesToChangeTheOwnersRole(t *testing.T) {
	svc, store, _ := newTestService()
	store.userByEmail["owner@example.com"] = 5

	org, err := svc.CreateOrganization(context.Background(), "Owned", "", "owner@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := svc.UpsertMemberForOrgID(context.Background(), org.ID, 5, RoleMember); err == nil {
		t.Fatal("expected the owner's role change to be refused")
	}
	// A non-owner member is still editable.
	if _, err := svc.UpsertMemberForOrgID(context.Background(), org.ID, 6, RoleMember); err != nil {
		t.Fatalf("a non-owner member must stay editable: %v", err)
	}
}

func TestRemoveMemberForOrgRefusesToRemoveTheOwner(t *testing.T) {
	svc, store, _ := newTestService()
	store.userByEmail["owner@example.com"] = 5

	org, err := svc.CreateOrganization(context.Background(), "Owned", "", "owner@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if err := svc.RemoveMemberForOrg(context.Background(), org.ID, 5); err == nil {
		t.Fatal("expected the owner's removal to be refused")
	}
}

// failingOwnerWriteStore fails the owner_id write once, after the auth-side
// transfer has already succeeded — the window where the two stores can split.
type failingOwnerWriteStore struct {
	*fakeStore
	failOwnerWrites int
}

func (f *failingOwnerWriteStore) SetOrganizationOwner(ctx context.Context, orgID, ownerUserID uint) error {
	if f.failOwnerWrites > 0 {
		f.failOwnerWrites--
		return errors.New("transient write failure")
	}
	return f.fakeStore.SetOrganizationOwner(ctx, orgID, ownerUserID)
}

// Auth's transfer is atomic but core's owner_id write is a separate statement.
// If it fails afterwards, auth has the new owner while core still names the
// old one — and impersonate-owner and the platform UI both read owner_id, so
// they would enter as someone auth no longer considers the owner. The transfer
// has to be put back.
func TestSetOrganizationOwnerRollsBackTheTransferWhenTheLocalWriteFails(t *testing.T) {
	base := newFakeStore()
	store := &failingOwnerWriteStore{fakeStore: base}
	sync := &fakeSync{}
	svc := NewService(store, nil)
	svc.SetOrgSync(sync)
	svc.SetRBACMirror(sync)
	transfers := &fakeTransferrer{}
	svc.SetOwnershipTransferrer(transfers)
	base.userByEmail["old@example.com"] = 1
	base.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Handover", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	transfers.calls = nil
	store.failOwnerWrites = 1

	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err == nil {
		t.Fatal("expected the local write failure to surface")
	}

	if len(transfers.calls) != 2 {
		t.Fatalf("expected the transfer and its rollback, got %#v", transfers.calls)
	}
	forward, back := transfers.calls[0], transfers.calls[1]
	if forward.from != 1 || forward.to != 2 {
		t.Fatalf("first call should be the hand-over 1 -> 2, got %#v", forward)
	}
	if back.from != 2 || back.to != 1 {
		t.Fatalf("second call should put auth back 2 -> 1, got %#v", back)
	}
	if got := base.orgs[org.ID].OwnerID; got == nil || *got != 1 {
		t.Fatalf("core must still name the incumbent, got %#v", got)
	}
}

// The platform-scoped appointment endpoints exist so an organization with no
// admin can be given one — appointing somebody ELSE hands the org to a person
// who can then be impersonated on the record. Appointing YOURSELF converts
// platform standing straight into org standing with no impersonation and no
// owner in the audit row, which is the wall's most obvious bypass.
func TestAddOrganizationAdminRefusesSelfAppointment(t *testing.T) {
	svc, store, _ := newTestService()
	org, err := svc.CreateOrganization(context.Background(), "Target", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	store.userByEmail["operator@example.com"] = 900

	if _, err := svc.AddOrganizationAdmin(context.Background(), org.ID, "operator@example.com", 900); err == nil {
		t.Fatal("a platform operator must not appoint themselves an org admin")
	}
	// Appointing somebody else is exactly what the endpoint is for.
	store.userByEmail["colleague@example.com"] = 901
	if _, err := svc.AddOrganizationAdmin(context.Background(), org.ID, "colleague@example.com", 900); err != nil {
		t.Fatalf("appointing another user must still work: %v", err)
	}
}

func TestSetOrganizationOwnerRefusesSelfAppointment(t *testing.T) {
	svc, store, _ := newTestService()
	org, err := svc.CreateOrganization(context.Background(), "Target", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	store.userByEmail["operator@example.com"] = 900

	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "operator@example.com", 900); err == nil {
		t.Fatal("a platform operator must not make themselves the owner")
	}
}

// Without a transfer port the promotion and the demotion are two writes. The
// order matters: demoting first meant a failed owner_id write left the
// organization with NO live owner in either store — the incumbent had already
// stepped down and the successor was never recorded. Recording first leaves
// two owners on failure, which re-running the endpoint fixes; no owner is what
// the owner floor exists to prevent.
func TestSetOrganizationOwnerWithoutTransferPortNeverLeavesTheOrgOwnerless(t *testing.T) {
	base := newFakeStore()
	store := &failingOwnerWriteStore{fakeStore: base}
	sync := &fakeSync{}
	svc := NewService(store, nil)
	svc.SetOrgSync(sync)
	svc.SetRBACMirror(sync)
	// Deliberately NO ownership transferrer.
	base.userByEmail["old@example.com"] = 1
	base.userByEmail["new@example.com"] = 2

	org, err := svc.CreateOrganization(context.Background(), "Single store", "", "old@example.com")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	rolesBefore := len(sync.roles)
	store.failOwnerWrites = 1

	if _, err := svc.SetOrganizationOwner(context.Background(), org.ID, "new@example.com", 7); err == nil {
		t.Fatal("expected the owner_id write failure to surface")
	}

	// The incumbent must NOT have been demoted, so the org still has an owner.
	for _, role := range sync.roles[rolesBefore:] {
		if role == string(RoleAdmin) {
			t.Fatalf("the incumbent was demoted before the owner_id write landed: %#v", sync.roles[rolesBefore:])
		}
	}
	if got := base.orgs[org.ID].OwnerID; got == nil || *got != 1 {
		t.Fatalf("core must still name the incumbent, got %#v", got)
	}
}

// Nothing in the codebase ever sets is_default — it is read in two places and
// written in none, and no migration seeds a row — so a fresh install has no
// default organization, and a multi-org install has no reason to want one.
//
// Auto-enrollment used to propagate that as an error, which travelled out of
// userbootstrap.Materialize to POST /v1/me/bootstrap. The OIDC callback awaits
// that call and treats 404 as fatal (not in its retryable set), so every login
// on a fresh deployment died with "Post-login setup failed (404)" and retrying
// never helped. Verified against a live stack before the fix.
func TestAutoEnrollIfAllowed_NoDefaultOrgIsNotAnError(t *testing.T) {
	store := newFakeStore() // no organizations at all -> no default
	svc := NewService(store, nil)

	enrolled, err := svc.AutoEnrollIfAllowed(context.Background(), 42, "someone@corp.test")

	if err != nil {
		t.Fatalf("a missing default organization must not fail the login bootstrap, got %v", err)
	}
	if enrolled {
		t.Fatalf("nothing to enrol into, so enrolled must be false")
	}
}

// The single-org path must keep working: with a default org whose domain
// matches, the user is still enrolled.
func TestAutoEnrollIfAllowed_StillEnrollsWhenADefaultOrgExists(t *testing.T) {
	store := newFakeStore()
	store.orgs[1] = &Organization{
		ID:                  1,
		Name:                "Default",
		IsDefault:           true,
		AllowedEmailDomains: []string{"corp.test"},
	}
	svc := NewService(store, nil)

	enrolled, err := svc.AutoEnrollIfAllowed(context.Background(), 42, "someone@corp.test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !enrolled {
		t.Fatalf("a matching domain on the default org must still auto-enrol")
	}
	if m := store.members[mkey(1, 42)]; m == nil || m.Role != RoleMember {
		t.Fatalf("expected a member row for user 42 in org 1, got %+v", m)
	}
}

// A domain that does not match must not enrol.
func TestAutoEnrollIfAllowed_NonMatchingDomainDoesNotEnroll(t *testing.T) {
	store := newFakeStore()
	store.orgs[1] = &Organization{
		ID: 1, Name: "Default", IsDefault: true,
		AllowedEmailDomains: []string{"corp.test"},
	}
	svc := NewService(store, nil)

	enrolled, err := svc.AutoEnrollIfAllowed(context.Background(), 42, "outsider@example.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if enrolled {
		t.Fatalf("a non-matching domain must not enrol")
	}
}

// TestAddOrganizationAdminDoesNotPromoteWhenAnOwnerIsRecorded: the roster read
// lists live users only, so an organization whose recorded owner is a
// soft-deleted account presents an EMPTY roster here. That must not turn the
// next appointed admin into a second owner — organizations.owner_id says the
// scope has one, and replacing it is SetOrganizationOwner's job.
func TestAddOrganizationAdminDoesNotPromoteWhenAnOwnerIsRecorded(t *testing.T) {
	svc, store, sync := newTestService()
	deletedOwner := uint(99)
	store.orgs[7] = &Organization{ID: 7, Name: "Hansung", OwnerID: &deletedOwner}
	store.userByEmail["alex@example.com"] = 42

	member, err := svc.AddOrganizationAdmin(context.Background(), 7, "alex@example.com", 0)
	if err != nil {
		t.Fatalf("AddOrganizationAdmin: %v", err)
	}
	if member.Role != RoleAdmin {
		t.Fatalf("member role = %q, want admin", member.Role)
	}
	if len(sync.roles) != 1 || sync.roles[0] != "admin" {
		t.Fatalf("RBAC role granted = %v, want a plain admin grant while an owner is recorded", sync.roles)
	}
	if store.orgs[7].OwnerID == nil || *store.orgs[7].OwnerID != deletedOwner {
		t.Fatalf("owner_id = %v, must stay %d (a recorded owner is replaced only through the transfer path)", store.orgs[7].OwnerID, deletedOwner)
	}
}
