package application

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/billingcontract"
)

// fakeAPIKeyRepo is the package's single in-memory APIKeyRepository. It
// mirrors the SQL semantics the Postgres store implements: CreateAPIKey
// defaults a blank class to inference (the column DEFAULT), disabling is
// idempotent so the original instant survives, and neither disable direction
// touches a revoked key.
// It also implements OrgBindingRepository and the provisioning-intent port,
// because A2b makes the org binding part of every mint: a repository that
// cannot answer org questions makes Create refuse outright (see
// ErrOrgBindingUnsupported), so there is no useful key-only fake any more.
type fakeAPIKeyRepo struct {
	keys map[string]apikey.Key
	// teams holds the (user, org, team) triples this store accepts as a key's
	// default team attribution.
	teams map[[3]int64]bool
	// created records mints in order, for tests that assert on what was
	// persisted rather than on the returned key.
	created []apikey.Key
	nextID  int

	// orgs maps user id -> the orgs they are an active member of, in the
	// order ListUserOrganizations would return them.
	orgs map[int64][]identity.OrganizationMembership
	// subjects maps org id -> mirrored public_id. An org absent from here
	// resolves to ErrOrgSubjectUnresolved, which is how the "core has not
	// mirrored the org yet" case is exercised.
	subjects map[int64]string
	// intents is the provisioning-intent store, keyed by id.
	intents      map[string]orgprovisioning.Intent
	nextIntentID int
	// ownerViews maps org id -> the user the PP-3 read-back would find as its
	// active owner (membership + org/owner grant).
	//
	// Deliberately SEPARATE from `orgs`, which is the membership list
	// resolveBinding walks. Production reads these facts with different queries
	// against different tables, and keeping them apart here is what lets a test
	// reach the ACTIVE-intent shortcut at all: that path is only reachable while
	// the membership is invisible to sole-org resolution, and it must still be
	// able to prove the owner view.
	ownerViews map[int64]int64
	// ownerViewBroken forces the read-back to fail whatever is registered,
	// standing in for an org archived or an owner grant revoked after
	// activation.
	ownerViewBroken error
	// ownerViewChecks records every owner-view revalidation, so a test can
	// prove the mint went through it rather than inferring it from the outcome.
	ownerViewChecks []ownerViewCheck
}

// ownerViewCheck is one recorded revalidation: the triple the store would have
// re-proved under lock before inserting the row.
type ownerViewCheck struct {
	OrgID   int64
	UserID  int64
	Subject string
}

func newFakeAPIKeyRepo() *fakeAPIKeyRepo {
	return &fakeAPIKeyRepo{
		keys:       map[string]apikey.Key{},
		orgs:       map[int64][]identity.OrganizationMembership{},
		subjects:   map[int64]string{},
		intents:    map[string]orgprovisioning.Intent{},
		ownerViews: map[int64]int64{},
	}
}

// seedLegacyKey fabricates a PRE-MIGRATION unbound key, bypassing CreateAPIKey
// on purpose.
//
// It has to bypass it: the fake now mirrors the database's PB-4 guard, which
// refuses to create an unbound key through any normal path. That is the same
// friction insertUnboundAPIKey imposes on the DB-backed suite, and for the same
// reason — anything wanting such a row is explicitly simulating history.
func (f *fakeAPIKeyRepo) seedLegacyKey(userID int64, name string) apikey.Key {
	f.nextID++
	key := apikey.Key{
		ID:        fmt.Sprintf("key-%d", f.nextID),
		UserID:    userID,
		Name:      name,
		Kind:      apikey.KindInference,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	f.keys[key.ID] = key
	return key
}

// withOrg registers an org the user is a member of, together with its
// mirrored public_id (the billing subject).
func (f *fakeAPIKeyRepo) withOrg(userID, orgID int64, publicID string) *fakeAPIKeyRepo {
	f.orgs[userID] = append(f.orgs[userID], identity.OrganizationMembership{ID: orgID, PublicID: publicID})
	f.subjects[orgID] = publicID
	return f
}

// withTeam registers a team attribution the user is eligible for. The real
// store answers this with a live same-org membership carrying team.view; the
// fake records the triple the service asks about.
func (f *fakeAPIKeyRepo) withTeam(userID, orgID, teamID int64) *fakeAPIKeyRepo {
	if f.teams == nil {
		f.teams = map[[3]int64]bool{}
	}
	f.teams[[3]int64{userID, orgID, teamID}] = true
	return f
}

func (f *fakeAPIKeyRepo) IsDefaultTeamMember(_ context.Context, userID, orgID, teamID int64) (bool, error) {
	return f.teams[[3]int64{userID, orgID, teamID}], nil
}

func (f *fakeAPIKeyRepo) IsOrgMember(_ context.Context, userID, orgID int64) (bool, error) {
	for _, org := range f.orgs[userID] {
		if org.ID == orgID {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeAPIKeyRepo) ListUserOrganizations(_ context.Context, userID int64) ([]identity.OrganizationMembership, error) {
	return f.orgs[userID], nil
}

func (f *fakeAPIKeyRepo) ResolveOrgBinding(_ context.Context, orgID int64) (string, error) {
	if subject, ok := f.subjects[orgID]; ok && subject != "" {
		return subject, nil
	}
	return "", authpostgres.ErrOrgSubjectUnresolved
}

func (f *fakeAPIKeyRepo) OnboardingEligible(context.Context, int64) (bool, error) { return true, nil }

func (f *fakeAPIKeyRepo) PreserveOnboardingActiveOrganization(context.Context, int64) error {
	return nil
}

func (f *fakeAPIKeyRepo) EnsureLiveProvisioningIntent(_ context.Context, userID int64, deadline time.Time) (orgprovisioning.Intent, error) {
	// Mirrors the partial unique index: at most one LIVE intent per user, and
	// a second concurrent request converges on it (PP-4).
	for _, intent := range f.intents {
		if intent.OwnerUserID == userID && intent.Live() {
			return intent, nil
		}
	}
	// Mirrors the store: an existing ORG-BEARING intent is reused rather than
	// rivalled. A revivable one comes back REQUESTED with a fresh deadline; an
	// ACTIVE one is returned as-is so the caller binds to its org instead of
	// parking a key behind a finished intent.
	for id, intent := range f.intents {
		if intent.OwnerUserID != userID || intent.OrganizationID == 0 {
			continue
		}
		if billingcontract.ProvisioningUsableForInference(intent.State) {
			return intent, nil
		}
		intent.State = billingcontract.ProvisioningRequested
		intent.FailureReason = billingcontract.ReasonNone
		intent.DeadlineAt = deadline
		intent.StateVersion++
		f.intents[id] = intent
		return intent, nil
	}
	f.nextIntentID++
	intent := orgprovisioning.Intent{
		ID:           fmt.Sprintf("intent-%d", f.nextIntentID),
		OwnerUserID:  userID,
		State:        billingcontract.ProvisioningRequested,
		DeadlineAt:   deadline,
		StateVersion: 1,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	f.intents[intent.ID] = intent
	return intent, nil
}

// withOwnerView registers the PP-3 facts the read-back proves — the mirrored
// public_id, and the org's active owner — WITHOUT adding the org to the user's
// membership list.
//
// That asymmetry is the point: it reproduces the only window in which the
// ACTIVE-intent shortcut is reachable in production (the membership row not yet
// visible to sole-org resolution, while the read-back can still see the four
// facts).
func (f *fakeAPIKeyRepo) withOwnerView(userID, orgID int64, publicID string) *fakeAPIKeyRepo {
	f.subjects[orgID] = publicID
	f.ownerViews[orgID] = userID
	return f
}

// CreateAPIKeyVerifyingOwnerView mirrors the store: the owner-view read-back and
// the INSERT are ONE step, so no test can pass against a fake that verifies and
// then writes as two — which is the very window this method exists to close.
func (f *fakeAPIKeyRepo) CreateAPIKeyVerifyingOwnerView(ctx context.Context, key apikey.Key) (apikey.Key, error) {
	f.ownerViewChecks = append(f.ownerViewChecks, ownerViewCheck{
		OrgID: key.OrganizationID, UserID: key.UserID, Subject: key.BillingSubjectID,
	})
	if f.ownerViewBroken != nil {
		return apikey.Key{}, f.ownerViewBroken
	}
	if subject, ok := f.subjects[key.OrganizationID]; !ok || subject != key.BillingSubjectID {
		return apikey.Key{}, fmt.Errorf("%w: org %d does not mirror %q",
			orgprovisioning.ErrReadBackIncomplete, key.OrganizationID, key.BillingSubjectID)
	}
	if owner, ok := f.ownerViews[key.OrganizationID]; !ok || owner != key.UserID {
		return apikey.Key{}, fmt.Errorf("%w: user %d is not the active owner of org %d",
			orgprovisioning.ErrReadBackIncomplete, key.UserID, key.OrganizationID)
	}
	return f.CreateAPIKey(ctx, key)
}

func (f *fakeAPIKeyRepo) BindAPIKey(_ context.Context, keyID string, orgID int64, subjectID string) (apikey.Key, bool, error) {
	k, ok := f.keys[keyID]
	// Mirrors the conditional UPDATE: only an unbound live key matches.
	if !ok || k.RevokedAt != nil || k.OrganizationID != 0 || k.BillingSubjectID != "" {
		return apikey.Key{}, false, nil
	}
	k.OrganizationID = orgID
	k.BillingSubjectID = subjectID
	f.keys[keyID] = k
	return k, true, nil
}

func (f *fakeAPIKeyRepo) FindProvisioningIntent(_ context.Context, id string) (orgprovisioning.Intent, bool, error) {
	intent, ok := f.intents[id]
	return intent, ok, nil
}

func (f *fakeAPIKeyRepo) ListProvisioningIntentsByState(_ context.Context, state billingcontract.ProvisioningState, _ int) ([]orgprovisioning.Intent, error) {
	var out []orgprovisioning.Intent
	for _, intent := range f.intents {
		if intent.State == state {
			out = append(out, intent)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeAPIKeyRepo) TransitionProvisioningIntent(_ context.Context, id string, next orgprovisioning.Intent, fromVersion int64) (orgprovisioning.Intent, bool, error) {
	current, ok := f.intents[id]
	if !ok || current.StateVersion != fromVersion {
		return orgprovisioning.Intent{}, false, nil
	}
	f.intents[id] = next
	// The store performs the key-side effect inside the same transaction, so
	// the fake performs it here too — otherwise a test could pass against a
	// fake that activated an intent while leaving its keys pending.
	for keyID, key := range f.keys {
		if key.ProvisioningIntentID != id {
			continue
		}
		switch {
		case billingcontract.ProvisioningUsableForInference(next.State):
			if key.RevokedAt == nil && key.OrganizationID == 0 && key.BillingSubjectID == "" {
				key.OrganizationID = next.OrganizationID
				key.BillingSubjectID = next.BillingSubjectID
			}
		case billingcontract.ProvisioningRevokesKey(next.State, next.FailureReason):
			if key.RevokedAt == nil {
				now := time.Now().UTC()
				key.RevokedAt = &now
			}
		}
		key.ProvisioningState = string(next.State)
		f.keys[keyID] = key
	}
	return next, true, nil
}

func (f *fakeAPIKeyRepo) ExpireProvisioningIntents(ctx context.Context, now time.Time, _ int) ([]orgprovisioning.Intent, error) {
	var closed []orgprovisioning.Intent
	var ids []string
	for id := range f.intents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		intent := f.intents[id]
		if !intent.Expired(now) {
			continue
		}
		req := orgprovisioning.Transition{
			ExpectedVersion: intent.StateVersion,
			State:           billingcontract.ProvisioningFailed,
			Reason:          billingcontract.ReasonTimeout,
		}
		if err := orgprovisioning.Validate(intent, req); err != nil {
			continue
		}
		next := orgprovisioning.Merge(intent, req, now, time.Time{})
		updated, ok, err := f.TransitionProvisioningIntent(ctx, id, next, intent.StateVersion)
		if err != nil || !ok {
			continue
		}
		// No separate revoke here: FAILED(timeout) revokes inside the
		// transition, exactly as the store does. The fake mirrors that so a
		// test cannot pass against a fake whose atomicity differs from
		// production's.
		closed = append(closed, updated)
	}
	return closed, nil
}

func (f *fakeAPIKeyRepo) CreateAPIKey(_ context.Context, key apikey.Key) (apikey.Key, error) {
	// Mirror the database guards, so a test cannot pass against a fake that is
	// laxer than production. The shape rules are the whole point of PB-4.
	switch {
	case key.ProvisioningIntentID == "" && key.BillingSubjectID == "":
		return apikey.Key{}, errors.New("fake: refusing to create an unbound key (PB-4)")
	case key.ProvisioningIntentID != "" && (key.BillingSubjectID != "" || key.OrganizationID != 0):
		return apikey.Key{}, errors.New("fake: refusing a key carrying both a provisioning intent and a binding")
	}
	if key.ProvisioningIntentID != "" {
		intent, ok := f.intents[key.ProvisioningIntentID]
		if !ok {
			return apikey.Key{}, errors.New("fake: provisioning intent does not exist")
		}
		if intent.OwnerUserID != key.UserID {
			return apikey.Key{}, errors.New("fake: provisioning intent belongs to another user")
		}
		if !intent.Live() {
			return apikey.Key{}, errors.New("fake: provisioning intent is not live")
		}
	}
	f.nextID++
	key.ID = fmt.Sprintf("key-%d", f.nextID)
	if key.Kind == "" {
		key.Kind = apikey.KindInference
	}
	f.keys[key.ID] = key
	f.created = append(f.created, key)
	return key, nil
}

func (f *fakeAPIKeyRepo) ListAPIKeys(_ context.Context, userID int64, includeSystem bool) ([]apikey.Key, error) {
	var out []apikey.Key
	for _, k := range f.keys {
		if k.UserID != userID || (!includeSystem && k.IsSystem) {
			continue
		}
		out = append(out, k)
	}
	return out, nil
}

func (f *fakeAPIKeyRepo) FindAPIKeyByID(_ context.Context, id string) (apikey.Key, bool, error) {
	k, ok := f.keys[id]
	return k, ok, nil
}

func (f *fakeAPIKeyRepo) FindActiveSystemAPIKey(_ context.Context, userID int64) (apikey.Key, bool, error) {
	for _, k := range f.keys {
		if k.UserID == userID && k.IsSystem && k.RevokedAt == nil && k.DisabledAt == nil {
			return k, true, nil
		}
	}
	return apikey.Key{}, false, nil
}

func (f *fakeAPIKeyRepo) RevokeAPIKey(_ context.Context, id string, revokedAt time.Time) error {
	k, ok := f.keys[id]
	if !ok || k.RevokedAt != nil {
		return nil
	}
	k.RevokedAt = &revokedAt
	f.keys[id] = k
	return nil
}

func (f *fakeAPIKeyRepo) SetAPIKeyDisabled(_ context.Context, id string, disabled bool) (apikey.Key, bool, error) {
	k, ok := f.keys[id]
	if !ok || k.RevokedAt != nil {
		return apikey.Key{}, false, nil
	}
	switch {
	case !disabled:
		k.DisabledAt = nil
	case k.DisabledAt == nil:
		now := time.Now().UTC()
		k.DisabledAt = &now
	}
	f.keys[id] = k
	return k, true, nil
}

func (f *fakeAPIKeyRepo) HardDeleteAPIKey(_ context.Context, id string) error {
	delete(f.keys, id)
	return nil
}

// newTestAPIKeyService gives testUser exactly one org, so the pre-A2b tests
// (class defaults, reversible disable, system keys) exercise the ordinary
// bound path. The zero-org, multi-org and unresolved-subject cases each build
// their own repo.
func newTestAPIKeyService() (*APIKeyService, *fakeAPIKeyRepo) {
	repo := newFakeAPIKeyRepo().withOrg(testUser.ID, testOrgID, testOrgSubject)
	return NewAPIKeyService(repo, APIKeyConfig{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}), repo
}

var testUser = identity.User{ID: 7, Subject: "uuid-7"}

const (
	testOrgID      = int64(31)
	testOrgSubject = "org_00000000000000a1"
)

func TestCreateDefaultsToInferenceClass(t *testing.T) {
	svc, _ := newTestAPIKeyService()
	created, err := svc.Create(context.Background(), CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Key.Kind != apikey.KindInference {
		t.Fatalf("kind = %q, want %q", created.Key.Kind, apikey.KindInference)
	}
}

func TestCreateAcceptsManagementClassAndRejectsUnknown(t *testing.T) {
	svc, _ := newTestAPIKeyService()
	created, err := svc.Create(context.Background(), CreateAPIKeyInput{
		User: testUser, Name: "dashboard", Kind: apikey.KindManagement,
	})
	if err != nil {
		t.Fatalf("create management: %v", err)
	}
	if created.Key.Kind != apikey.KindManagement {
		t.Fatalf("kind = %q, want %q", created.Key.Kind, apikey.KindManagement)
	}

	if _, err := svc.Create(context.Background(), CreateAPIKeyInput{
		User: testUser, Name: "bogus", Kind: apikey.Kind("root"),
	}); !errors.Is(err, apikey.ErrInvalidKind) {
		t.Fatalf("create with unknown kind err = %v, want ErrInvalidKind", err)
	}
}

func TestSetDisabledIsIdempotentAndReversible(t *testing.T) {
	svc, _ := newTestAPIKeyService()
	ctx := context.Background()
	created, err := svc.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.Key.ID

	disabled, err := svc.SetDisabled(ctx, testUser, id, true)
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if disabled.DisabledAt == nil {
		t.Fatal("disable did not set disabled_at")
	}
	first := *disabled.DisabledAt

	// Idempotent: a second disable succeeds and keeps the original instant,
	// so a double-click cannot rewrite the audit trail.
	again, err := svc.SetDisabled(ctx, testUser, id, true)
	if err != nil {
		t.Fatalf("re-disable: %v", err)
	}
	if again.DisabledAt == nil || !again.DisabledAt.Equal(first) {
		t.Fatalf("re-disable moved disabled_at: %v -> %v", first, again.DisabledAt)
	}
	if got := apikey.Status(again, time.Now()); got != apikey.StatusDisabled {
		t.Fatalf("status = %q, want disabled", got)
	}

	enabled, err := svc.SetDisabled(ctx, testUser, id, false)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	if enabled.DisabledAt != nil {
		t.Fatalf("enable did not clear disabled_at: %v", enabled.DisabledAt)
	}
	if got := apikey.Status(enabled, time.Now()); got != apikey.StatusActive {
		t.Fatalf("status after enable = %q, want active", got)
	}
}

// TestRevokedKeyCannotBeReEnabled is the core lifecycle invariant:
// revocation is terminal, so the reversible-disable machinery must never
// resurrect a revoked credential.
func TestRevokedKeyCannotBeReEnabled(t *testing.T) {
	svc, _ := newTestAPIKeyService()
	ctx := context.Background()
	created, err := svc.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.Key.ID
	if _, err := svc.SetDisabled(ctx, testUser, id, true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := svc.Revoke(ctx, testUser, id); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := svc.SetDisabled(ctx, testUser, id, false); !errors.Is(err, apikey.ErrRevoked) {
		t.Fatalf("enable revoked key err = %v, want ErrRevoked", err)
	}
	if _, err := svc.SetDisabled(ctx, testUser, id, true); !errors.Is(err, apikey.ErrRevoked) {
		t.Fatalf("disable revoked key err = %v, want ErrRevoked", err)
	}
}

// TestSetDisabledRejectsNonOwner: ownership is enforced with the same shape
// Revoke/Delete use — "not yours" is indistinguishable from "not found", so
// the endpoint cannot be used to probe other principals' key ids.
func TestSetDisabledRejectsNonOwnerAndMissing(t *testing.T) {
	svc, _ := newTestAPIKeyService()
	ctx := context.Background()
	created, err := svc.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	other := identity.User{ID: 99}
	if _, err := svc.SetDisabled(ctx, other, created.Key.ID, true); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("non-owner disable err = %v, want ErrNotFound", err)
	}
	if _, err := svc.SetDisabled(ctx, testUser, "nope", true); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("missing key disable err = %v, want ErrNotFound", err)
	}
	if _, err := svc.SetDisabled(ctx, testUser, "  ", true); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("blank key id err = %v, want ErrNotFound", err)
	}
	if _, err := svc.Get(ctx, other, created.Key.ID); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("non-owner get err = %v, want ErrNotFound", err)
	}
}

// lostRowRepo makes the conditional disable-write miss, simulating the row
// changing between findOwnedKey's read and the UPDATE. `vanish` decides
// whether the row is also gone by the time the service re-reads it.
type lostRowRepo struct {
	*fakeAPIKeyRepo
	vanish bool
}

func (r *lostRowRepo) SetAPIKeyDisabled(context.Context, string, bool) (apikey.Key, bool, error) {
	if r.vanish {
		r.keys = map[string]apikey.Key{}
	}
	return apikey.Key{}, false, nil
}

// TestSetDisabledClassifiesLostRow: a conditional write that matches nothing
// must not be reported as "revoked" on faith. The store's WHERE covers both
// "revoked" and "no such row", and the row really can vanish (a concurrent
// permanent delete, or the owner being deleted and the FK cascading), so the
// service re-reads to find out which happened.
func TestSetDisabledClassifiesLostRow(t *testing.T) {
	ctx := context.Background()

	// Case 1: the row is GONE on re-read -> not found, never "revoked".
	// The org matters: an unbound key is refused by the mutation guard before
	// SetDisabled ever reaches the conditional write this test is about.
	base := newFakeAPIKeyRepo().withOrg(testUser.ID, testOrgID, testOrgSubject)
	svc := NewAPIKeyService(&lostRowRepo{fakeAPIKeyRepo: base, vanish: true}, APIKeyConfig{DefaultTTL: time.Hour})
	created, err := svc.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.SetDisabled(ctx, testUser, created.Key.ID, true); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("deleted-row disable err = %v, want ErrNotFound", err)
	}

	// Case 2: the row is still live and NOT revoked on re-read -> a retryable
	// conflict, not a fabricated terminal state.
	base2 := newFakeAPIKeyRepo().withOrg(testUser.ID, testOrgID, testOrgSubject)
	svc2 := NewAPIKeyService(&lostRowRepo{fakeAPIKeyRepo: base2}, APIKeyConfig{DefaultTTL: time.Hour})
	created2, err := svc2.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc2.SetDisabled(ctx, testUser, created2.Key.ID, true); !errors.Is(err, apikey.ErrConflict) {
		t.Fatalf("live-row lost-write err = %v, want ErrConflict", err)
	}

	// Case 3: the row IS revoked on re-read -> ErrRevoked, the terminal state.
	base3 := newFakeAPIKeyRepo().withOrg(testUser.ID, testOrgID, testOrgSubject)
	svc3 := NewAPIKeyService(&lostRowRepo{fakeAPIKeyRepo: base3}, APIKeyConfig{DefaultTTL: time.Hour})
	created3, err := svc3.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	revoked := time.Now().UTC()
	k := base3.keys[created3.Key.ID]
	k.RevokedAt = &revoked
	base3.keys[created3.Key.ID] = k
	if _, err := svc3.SetDisabled(ctx, testUser, created3.Key.ID, true); !errors.Is(err, apikey.ErrRevoked) {
		t.Fatalf("revoked-row disable err = %v, want ErrRevoked", err)
	}
}

// TestGetOrCreateSystemSkipsDisabledKey: "get or create an ACTIVE system
// key" must not hand back a credential every validation path refuses.
func TestGetOrCreateSystemSkipsDisabledKey(t *testing.T) {
	svc, _ := newTestAPIKeyService()
	ctx := context.Background()
	first, err := svc.GetOrCreateSystem(ctx, testUser, time.Hour)
	if err != nil {
		t.Fatalf("first system key: %v", err)
	}
	reused, err := svc.GetOrCreateSystem(ctx, testUser, time.Hour)
	if err != nil {
		t.Fatalf("reuse system key: %v", err)
	}
	if reused.Key.ID != first.Key.ID {
		t.Fatalf("live system key was not reused: %q vs %q", reused.Key.ID, first.Key.ID)
	}

	if _, err := svc.SetDisabled(ctx, testUser, first.Key.ID, true); err != nil {
		t.Fatalf("disable system key: %v", err)
	}
	fresh, err := svc.GetOrCreateSystem(ctx, testUser, time.Hour)
	if err != nil {
		t.Fatalf("system key after disable: %v", err)
	}
	if fresh.Key.ID == first.Key.ID {
		t.Fatal("disabled system key was handed back instead of minting a new one")
	}
}

func (f *fakeAPIKeyRepo) ListAPIKeysByIDs(_ context.Context, userID int64, ids []string) ([]apikey.Key, error) {
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	var out []apikey.Key
	for _, k := range f.keys {
		if k.UserID != userID {
			continue
		}
		if _, ok := want[k.ID]; ok {
			out = append(out, k)
		}
	}
	return out, nil
}

// TestOwnerCannotReEnableAKeyAnOrganizationDisabled: a key disabled
// with its owner's membership (disable or removal) is the organization's to
// turn back on, never the owner's.
func TestOwnerCannotReEnableAKeyAnOrganizationDisabled(t *testing.T) {
	for _, reason := range []string{apikey.DisabledReasonOrgMembershipDisabled, apikey.DisabledReasonOrgMembershipRemoved} {
		svc, repo := newTestAPIKeyService()
		ctx := context.Background()
		created, err := svc.Create(ctx, CreateAPIKeyInput{User: testUser, Name: "ci"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		k := repo.keys[created.Key.ID]
		now := time.Now()
		k.DisabledAt, k.DisabledReason = &now, reason
		repo.keys[created.Key.ID] = k
		if _, err := svc.SetDisabled(ctx, testUser, created.Key.ID, false); !errors.Is(err, apikey.ErrDisabledByOrganization) {
			t.Fatalf("%s: enable err = %v, want ErrDisabledByOrganization", reason, err)
		}
		if repo.keys[created.Key.ID].DisabledAt == nil {
			t.Fatalf("%s: the key was re-enabled", reason)
		}
	}
}
