package application

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/clisession"
	"tokamak/auth/internal/domain/identity"
)

type fakeCLISessionRepo struct {
	sessions map[string]clisession.Session
	nextID   int
	// takenCodes forces ErrUserCodeTaken for the first N creates.
	takenCreates int
}

func newFakeCLISessionRepo() *fakeCLISessionRepo {
	return &fakeCLISessionRepo{sessions: map[string]clisession.Session{}}
}

func (r *fakeCLISessionRepo) CreateCLILoginSession(_ context.Context, in clisession.Session) (clisession.Session, error) {
	if r.takenCreates > 0 {
		r.takenCreates--
		return clisession.Session{}, clisession.ErrUserCodeTaken
	}
	r.nextID++
	in.ID = "00000000-0000-0000-0000-00000000000" + string(rune('0'+r.nextID))
	in.CreatedAt = time.Now().UTC()
	in.UpdatedAt = in.CreatedAt
	r.sessions[in.ID] = in
	return in, nil
}

func (r *fakeCLISessionRepo) FindCLILoginSessionByID(_ context.Context, id string) (clisession.Session, bool, error) {
	s, ok := r.sessions[id]
	return s, ok, nil
}

func (r *fakeCLISessionRepo) FindCLILoginSessionByUserCode(_ context.Context, code string) (clisession.Session, bool, error) {
	for _, s := range r.sessions {
		if s.UserCode == code {
			return s, true, nil
		}
	}
	return clisession.Session{}, false, nil
}

func (r *fakeCLISessionRepo) DecideCLILoginSession(_ context.Context, id string, approved bool, userID int64, at time.Time, approval ...clisession.Approval) (bool, error) {
	s, ok := r.sessions[id]
	if !ok || s.Status != clisession.StatusPending || at.After(s.ExpiresAt) {
		return false, nil
	}
	s.Status = clisession.StatusDenied
	if approved {
		s.Status = clisession.StatusApproved
	}
	s.UserID = userID
	if len(approval) > 0 {
		s.OrganizationID = approval[0].OrganizationID
		s.DefaultTeamID = approval[0].DefaultTeamID
		s.ReplaceKeyID = approval[0].ReplaceKeyID
	}
	s.ApprovedAt = &at
	r.sessions[id] = s
	return true, nil
}

func (r *fakeCLISessionRepo) ClaimCLILoginSession(_ context.Context, id string, at time.Time) (clisession.Session, bool, error) {
	s, ok := r.sessions[id]
	if !ok || s.Status != clisession.StatusApproved || s.ClaimedAt != nil || at.After(s.ExpiresAt) {
		return clisession.Session{}, false, nil
	}
	s.Status = clisession.StatusClaimed
	s.ClaimedAt = &at
	r.sessions[id] = s
	return s, true, nil
}

func (r *fakeCLISessionRepo) DeleteExpiredCLILoginSessions(_ context.Context, before time.Time) (int64, error) {
	var n int64
	for id, s := range r.sessions {
		if !s.ExpiresAt.After(before) {
			delete(r.sessions, id)
			n++
		}
	}
	return n, nil
}

type fakeUserResolver struct {
	users map[int64]identity.User
}

func (r *fakeUserResolver) FindUserByID(_ context.Context, id int64) (identity.User, bool, error) {
	u, ok := r.users[id]
	return u, ok, nil
}

// The in-memory APIKeyRepository lives in api_key_service_test.go — one fake
// per interface, so the CLI flow exercises exactly the store semantics the
// key-lifecycle tests assert.

func s256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const testVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk_padding43"

func newCLILoginFixture() (*CLILoginService, *fakeCLISessionRepo, *fakeAPIKeyRepo) {
	repo := newFakeCLISessionRepo()
	users := &fakeUserResolver{users: map[int64]identity.User{
		7: {ID: 7, Email: "dev@tokamak.local", Name: "Dev", ActiveOrganizationID: 3},
	}}
	// The approving user's active org must be a real membership with a
	// mirrored public_id: CLI keys bind like every other inference key
	// (contract PB-1), so a fixture with no orgs would park the key on a
	// provisioning intent and the flow under test would return a pending key.
	keyRepo := newFakeAPIKeyRepo().withOrg(7, 3, "org_00000000000000c1")
	keys := NewAPIKeyService(keyRepo, APIKeyConfig{})
	svc := NewCLILoginService(repo, users, keys, CLILoginConfig{TTL: time.Minute, PollInterval: 2})
	return svc, repo, keyRepo
}

func TestCLILoginCreateAndClaimHappyPath(t *testing.T) {
	svc, _, keyRepo := newCLILoginFixture()
	ctx := context.Background()
	challenge := s256Challenge(testVerifier)

	sess, err := svc.Create(ctx, challenge, "laptop (tokamak 2.5.0)")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(sess.UserCode) != 8 {
		t.Fatalf("user code = %q, want 8 chars", sess.UserCode)
	}

	// Pending poll with the right verifier reports pending, mints nothing.
	claim, err := svc.Claim(ctx, sess.ID, testVerifier)
	if err != nil || claim.Status != clisession.StatusPending {
		t.Fatalf("pending claim = (%+v, %v), want pending", claim, err)
	}

	if err := svc.Decide(ctx, identity.User{ID: 7}, clisession.FormatUserCode(sess.UserCode), true); err != nil {
		t.Fatalf("Decide: %v", err)
	}

	claim, err = svc.Claim(ctx, sess.ID, testVerifier)
	if err != nil {
		t.Fatalf("approved claim: %v", err)
	}
	if claim.Status != clisession.StatusApproved || claim.Key == nil || claim.User == nil {
		t.Fatalf("approved claim = %+v, want approved with key+user", claim)
	}
	if !strings.HasPrefix(claim.Key.Secret, "sk_live_") {
		t.Fatalf("minted secret = %q, want sk_live_ prefix", claim.Key.Secret)
	}
	if claim.User.Email != "dev@tokamak.local" {
		t.Fatalf("claim user email = %q", claim.User.Email)
	}
	if len(keyRepo.created) != 1 || keyRepo.created[0].Source != apikey.SourceCLI {
		t.Fatalf("minted keys = %+v, want one cli-source key", keyRepo.created)
	}
	// A2b REVERSES the previous assertion, which required organization_id = 0
	// ("floating": ValidateAPIKey resolved the owner's live active org per
	// request). A floating payer is a MUTABLE payer, which contract PB-2
	// forbids — it makes historical spend un-attributable and lets a caller
	// shift cost by switching their active org. A CLI key now binds to the
	// approving user's org at mint, immutably, and carries the billing subject
	// that identifies the payer.
	if keyRepo.created[0].OrganizationID != 3 {
		t.Fatalf("cli key org = %d, want 3 (bound to the approver's active org)", keyRepo.created[0].OrganizationID)
	}
	if keyRepo.created[0].BillingSubjectID != "org_00000000000000c1" {
		t.Fatalf("cli key billing subject = %q, want the mirrored public_id", keyRepo.created[0].BillingSubjectID)
	}
	if keyRepo.created[0].ProvisioningIntentID != "" {
		t.Fatalf("cli key parked on intent %q, want a direct binding", keyRepo.created[0].ProvisioningIntentID)
	}
	// CLI keys call the LLM dialects, so they must mint as inference-class —
	// a management-class CLI key would be refused by the gateway on every
	// inference route.
	if keyRepo.created[0].Kind != apikey.KindInference {
		t.Fatalf("cli key kind = %q, want %q", keyRepo.created[0].Kind, apikey.KindInference)
	}

	// Second claim is burned.
	if _, err := svc.Claim(ctx, sess.ID, testVerifier); !errors.Is(err, ErrCLILoginExpired) {
		t.Fatalf("second claim err = %v, want ErrCLILoginExpired", err)
	}

	// A wrong verifier against the burned session must NOT reveal that it
	// settled: the verifier gate answers before any state is disclosed.
	wrong := strings.Repeat("z", 43)
	if _, err := svc.Claim(ctx, sess.ID, wrong); !errors.Is(err, clisession.ErrVerifierMismatch) {
		t.Fatalf("wrong-verifier claim on claimed session err = %v, want ErrVerifierMismatch", err)
	}
}

func TestCLILoginClaimRejectsWrongVerifier(t *testing.T) {
	svc, _, _ := newCLILoginFixture()
	ctx := context.Background()
	sess, err := svc.Create(ctx, s256Challenge(testVerifier), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := svc.Decide(ctx, identity.User{ID: 7}, sess.UserCode, true); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	wrong := strings.Repeat("x", 43)
	if _, err := svc.Claim(ctx, sess.ID, wrong); !errors.Is(err, clisession.ErrVerifierMismatch) {
		t.Fatalf("claim err = %v, want ErrVerifierMismatch", err)
	}
	// The mismatch must not burn the session: the real CLI still claims.
	if claim, err := svc.Claim(ctx, sess.ID, testVerifier); err != nil || claim.Status != clisession.StatusApproved {
		t.Fatalf("legit claim after mismatch = (%+v, %v), want approved", claim, err)
	}
}

func TestCLILoginDeniedAndExpired(t *testing.T) {
	svc, repo, _ := newCLILoginFixture()
	ctx := context.Background()

	sess, err := svc.Create(ctx, s256Challenge(testVerifier), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := svc.Decide(ctx, identity.User{ID: 7}, sess.UserCode, false); err != nil {
		t.Fatalf("Decide deny: %v", err)
	}
	claim, err := svc.Claim(ctx, sess.ID, testVerifier)
	if err != nil || claim.Status != clisession.StatusDenied {
		t.Fatalf("denied claim = (%+v, %v), want denied", claim, err)
	}
	// Settled sessions no longer resolve on the approve page.
	if _, ok, _ := svc.Lookup(ctx, sess.UserCode); ok {
		t.Fatal("Lookup resolved a settled session")
	}
	// Deciding again conflicts.
	if err := svc.Decide(ctx, identity.User{ID: 7}, sess.UserCode, true); !errors.Is(err, clisession.ErrNotPending) {
		t.Fatalf("re-decide err = %v, want ErrNotPending", err)
	}

	// Expired session claims as expired even with the right verifier.
	expired, err := svc.Create(ctx, s256Challenge(testVerifier), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	stale := repo.sessions[expired.ID]
	stale.ExpiresAt = time.Now().UTC().Add(-time.Second)
	repo.sessions[expired.ID] = stale
	if _, err := svc.Claim(ctx, expired.ID, testVerifier); !errors.Is(err, ErrCLILoginExpired) {
		t.Fatalf("expired claim err = %v, want ErrCLILoginExpired", err)
	}
	// Unknown session ids read the same as expired ones.
	if _, err := svc.Claim(ctx, "00000000-0000-0000-0000-0000000000ff", testVerifier); !errors.Is(err, ErrCLILoginExpired) {
		t.Fatalf("unknown claim err = %v, want ErrCLILoginExpired", err)
	}
}

func TestCLILoginCreateRetriesUserCodeCollisions(t *testing.T) {
	svc, repo, _ := newCLILoginFixture()
	repo.takenCreates = 2
	if _, err := svc.Create(context.Background(), s256Challenge(testVerifier), ""); err != nil {
		t.Fatalf("Create with collisions: %v", err)
	}
}

func TestCLILoginCreateRejectsBadChallenge(t *testing.T) {
	svc, _, _ := newCLILoginFixture()
	for _, bad := range []string{"", "short", strings.Repeat("a", 129), "has spaces" + strings.Repeat("a", 40), strings.Repeat("a", 42) + "+"} {
		if _, err := svc.Create(context.Background(), bad, ""); err == nil {
			t.Fatalf("Create accepted challenge %q", bad)
		}
	}
}

func TestCLILoginUserCodeNormalization(t *testing.T) {
	if got := clisession.NormalizeUserCode(" abcd-2345 "); got != "ABCD2345" {
		t.Fatalf("NormalizeUserCode = %q", got)
	}
	if got := clisession.FormatUserCode("ABCD2345"); got != "ABCD-2345" {
		t.Fatalf("FormatUserCode = %q", got)
	}
}

// TestCLILoginCarriesTheApprovedTeam: a key's default team is immutable once
// minted, and the mint happens in Claim — long after the approval page is
// gone. So the choice has to be recorded at approval and travel with the
// session, which is the whole reason cli_login_sessions grew the column.
func TestCLILoginCarriesTheApprovedTeam(t *testing.T) {
	svc, _, keyRepo := newCLILoginFixture()
	keyRepo.withTeam(7, 3, 42)
	ctx := context.Background()
	challenge := s256Challenge(testVerifier)

	sess, err := svc.Create(ctx, challenge, "laptop")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := svc.Decide(ctx, identity.User{ID: 7}, clisession.FormatUserCode(sess.UserCode), true,
		clisession.Approval{OrganizationID: 3, DefaultTeamID: 42}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	claim, err := svc.Claim(ctx, sess.ID, testVerifier)
	if err != nil || claim.Key == nil {
		t.Fatalf("claim = (%+v, %v), want a minted key", claim, err)
	}
	if len(keyRepo.created) != 1 || keyRepo.created[0].DefaultTeamID != 42 {
		t.Fatalf("minted key default team = %+v, want 42", keyRepo.created)
	}
}

// TestCLILoginRefusesATeamTheApproverIsNotOn: refuse while the approver is
// still on the page. Deferring to the mint would surface as a failed poll in
// a terminal, with the browser closed and nobody to tell.
func TestCLILoginRefusesATeamTheApproverIsNotOn(t *testing.T) {
	svc, repo, keyRepo := newCLILoginFixture()
	ctx := context.Background()
	sess, err := svc.Create(ctx, s256Challenge(testVerifier), "laptop")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	err = svc.Decide(ctx, identity.User{ID: 7}, clisession.FormatUserCode(sess.UserCode), true,
		clisession.Approval{OrganizationID: 3, DefaultTeamID: 99})
	if !errors.Is(err, apikey.ErrDefaultTeamUnavailable) {
		t.Fatalf("Decide with a foreign team = %v, want ErrDefaultTeamUnavailable", err)
	}
	if got := repo.sessions[sess.ID].Status; got != clisession.StatusPending {
		t.Fatalf("refused approval settled the session as %q", got)
	}
	if len(keyRepo.created) != 0 {
		t.Fatalf("refused approval minted %d key(s)", len(keyRepo.created))
	}
}

// TestCLILoginRefusesATeamTheCLIAndApproverDisagreeOn mirrors the payer rule:
// `tokamak auth --team` pre-declares a team on the session, and an approver
// choosing a different one is a disagreement about what is being authorised,
// not something to resolve silently.
func TestCLILoginRefusesATeamTheCLIAndApproverDisagreeOn(t *testing.T) {
	svc, _, _ := newCLILoginFixture()
	ctx := context.Background()
	sess, err := svc.Create(ctx, s256Challenge(testVerifier), "laptop",
		CLICreateOptions{OrganizationID: 3, DefaultTeamID: 42})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	err = svc.Decide(ctx, identity.User{ID: 7}, clisession.FormatUserCode(sess.UserCode), true,
		clisession.Approval{OrganizationID: 3, DefaultTeamID: 43})
	if !errors.Is(err, apikey.ErrInvalidRequest) {
		t.Fatalf("conflicting team = %v, want ErrInvalidRequest", err)
	}
}
