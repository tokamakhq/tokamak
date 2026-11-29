package postgres

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

func TestOnboardingEligibilityAndVerifiedIdentity(t *testing.T) {
	t.Setenv("INTERNAL_EMAIL", " , ")
	t.Setenv("SYSTEM_ADMIN_EMAIL", "operator@example.com")
	store := openTestStore(t)
	ctx := context.Background()
	for _, test := range []struct {
		name, email, provider            string
		verified, platform, shared, want bool
	}{
		{"customer", "person@example.com", "keycloak", true, false, false, true},
		{"preview_customer", "preview@tokamak.local", "preview_local", true, false, false, true},
		{"preview_operator", "operator@example.com", "preview_local", true, false, false, false},
		{"unverified", "unverified@example.com", "keycloak", false, false, false, false},
		{"restricted", "person@example.invalid", "keycloak", true, false, false, false},
		{"platform", "admin@example.com", "keycloak", true, true, false, false},
		{"allowlisted", "operator@example.com", "keycloak", true, false, false, false},
		{"platform_customer", "both@example.com", "keycloak", true, true, true, true},
		{"shared_customer", "shared@example.com", "keycloak", true, false, true, true},
		{"service", "agent@example.com", "service_account", true, false, false, false},
		{"subdomain", "person@sub.example.com", "keycloak", true, false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			user, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: test.provider, Issuer: "test", Subject: test.name, Email: test.email, EmailVerified: test.verified})
			if err != nil {
				t.Fatal(err)
			}
			if test.platform {
				roleID, err := store.systemRoleID(ctx, "platform", "owner")
				if err != nil {
					t.Fatal(err)
				}
				_, err = store.db.ExecContext(ctx, `INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id) VALUES ($1, 'user', $2, $3, 'platform', NULL)`, newRBACPublicID("rba"), strconv.FormatInt(user.ID, 10), roleID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if test.shared {
				seedMembership(t, store, seedOrg(t, store, test.name, false), user.ID, "active")
			}
			eligible, err := store.OnboardingEligible(ctx, user.ID)
			if err != nil || eligible != test.want {
				t.Fatalf("eligible=%v err=%v want=%v", eligible, err, test.want)
			}
			if !test.want {
				return
			}
			first, err := store.EnsureLiveProvisioningIntent(ctx, user.ID, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			again, err := store.EnsureLiveProvisioningIntent(ctx, user.ID, time.Now().Add(time.Hour))
			if err != nil || first.ID != again.ID {
				t.Fatalf("intent not idempotent: %v", err)
			}
		})
	}
	user, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "email_code", Issuer: "test", Subject: "proof", Email: "proof@example.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"type": "access", "sub": strconv.FormatInt(user.ID, 10), "iss": "tokamak-auth", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte("test-signing-secret"))
	if err != nil {
		t.Fatal(err)
	}
	principal, ok, err := store.IdentityFromBearer(ctx, raw)
	if err != nil || !ok || !principal.EmailVerified {
		t.Fatalf("session lost verification: %+v %v", principal, err)
	}
	_, err = store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "test", Subject: "proof", Email: "changed@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	principal, ok, err = store.IdentityFromBearer(ctx, raw)
	if err != nil || !ok || principal.EmailVerified {
		t.Fatalf("changed email inherited verification: %+v %v", principal, err)
	}
}

func TestOnboardingEligibilityAllowsVerifiedExternalSelfSignup(t *testing.T) {
	t.Setenv("INTERNAL_EMAIL", "internal.example")
	t.Setenv("SYSTEM_ADMIN_EMAIL", "")
	store := openTestStore(t)
	ctx := context.Background()
	user, err := store.UpsertUser(ctx, identity.ExternalIdentity{
		Provider: "keycloak", Issuer: "test", Subject: "external-self-signup",
		Email: "person@example.test", EmailVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.OnboardingEligible(ctx, user.ID); err != nil || eligible {
		t.Fatalf("closed policy: eligible=%v err=%v, want false", eligible, err)
	}
	store.SetSelfSignupEligibility(func(context.Context) bool { return true })
	if eligible, err := store.OnboardingEligible(ctx, user.ID); err != nil || !eligible {
		t.Fatalf("open policy: eligible=%v err=%v, want true", eligible, err)
	}
	first, err := store.EnsureLiveProvisioningIntent(ctx, user.ID, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.EnsureLiveProvisioningIntent(ctx, user.ID, time.Now().Add(time.Hour))
	if err != nil || first.ID != second.ID {
		t.Fatalf("self-signup intent is not idempotent: first=%v second=%v err=%v", first.ID, second.ID, err)
	}
	store.SetSelfSignupEligibility(func(context.Context) bool { return false })
	if eligible, err := store.OnboardingEligible(ctx, user.ID); err != nil || eligible {
		t.Fatalf("disabled policy: eligible=%v err=%v, want false", eligible, err)
	}
}

func TestOnboardingEligibilitySelfSignupKeepsSafetyGates(t *testing.T) {
	t.Setenv("INTERNAL_EMAIL", "internal.example")
	t.Setenv("SYSTEM_ADMIN_EMAIL", "admin@internal.example")
	store := openTestStore(t)
	store.SetSelfSignupEligibility(func(context.Context) bool { return true })
	ctx := context.Background()
	for _, test := range []struct {
		name     string
		email    string
		verified bool
		provider string
		admin    bool
		want     bool
	}{
		{name: "unverified", email: "person@example.test", provider: "keycloak"},
		{name: "service", email: "person@example.test", verified: true, provider: "service_account"},
		{name: "platform-only", email: "admin@internal.example", verified: true, provider: "keycloak", admin: true},
		{name: "malformed", email: "person", verified: true, provider: "keycloak"},
		{name: "disabled", email: "disabled@example.test", verified: true, provider: "keycloak"},
	} {
		t.Run(test.name, func(t *testing.T) {
			user, err := store.UpsertUser(ctx, identity.ExternalIdentity{
				Provider: test.provider, Issuer: "test", Subject: test.name,
				Email: test.email, EmailVerified: test.verified,
			})
			if err != nil {
				t.Fatal(err)
			}
			if test.admin {
				roleID, err := store.systemRoleID(ctx, "platform", "owner")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.ExecContext(ctx, `INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id) VALUES ($1, 'user', $2, $3, 'platform', NULL)`, newRBACPublicID("rba"), strconv.FormatInt(user.ID, 10), roleID); err != nil {
					t.Fatal(err)
				}
			}
			if test.name == "disabled" {
				if found, err := store.SetUserDisabled(ctx, user.ID, true); err != nil || !found {
					t.Fatalf("disable user: found=%v err=%v", found, err)
				}
			}
			eligible, err := store.OnboardingEligible(ctx, user.ID)
			if err != nil || eligible != test.want {
				t.Fatalf("eligible=%v err=%v want=%v", eligible, err, test.want)
			}
		})
	}
}

func TestOnboardingPreservesExistingEffectiveActiveOrganization(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	existing := seedUser(t, store, "existing-shared", "existing@example.com")
	shared := seedOrg(t, store, "A shared", false)
	seedMembership(t, store, shared, existing, "active")
	if err := store.PreserveOnboardingActiveOrganization(ctx, existing); err != nil {
		t.Fatal(err)
	}
	person, _, err := store.FindUserByID(ctx, existing)
	if err != nil || person.ActiveOrganizationID != shared {
		t.Fatalf("lost effective shared selection: %+v %v", person, err)
	}
	if _, err := store.EnsureLiveProvisioningIntent(ctx, existing, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	fresh := seedUser(t, store, "new-customer", "new@example.com")
	if err := store.PreserveOnboardingActiveOrganization(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureLiveProvisioningIntent(ctx, fresh, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	seedMembership(t, store, shared, fresh, "active")
	if err := store.PreserveOnboardingActiveOrganization(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	person, _, err = store.FindUserByID(ctx, fresh)
	if err != nil || person.ActiveOrganizationID != 0 {
		t.Fatalf("new domain membership became default: %+v %v", person, err)
	}
}

func TestOnboardingRetryPreservesSharedSelectionAfterHistoricalFailure(t *testing.T) {
	for _, operator := range []bool{false, true} {
		t.Run(strconv.FormatBool(operator), func(t *testing.T) {
			store := openTestStore(t)
			ctx := context.Background()
			userID := seedUser(t, store, "retry-customer", "retry@example.com")
			intent, err := store.EnsureLiveProvisioningIntent(ctx, userID, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			next := orgprovisioning.Merge(intent, orgprovisioning.Transition{
				State: billingcontract.ProvisioningFailed, Reason: billingcontract.ReasonTimeout,
			}, time.Now(), time.Time{})
			failed, ok, err := store.TransitionProvisioningIntent(ctx, intent.ID, next, intent.StateVersion)
			if err != nil || !ok {
				t.Fatalf("fail original attempt: %v %v", ok, err)
			}
			shared := seedOrg(t, store, "Existing shared", false)
			seedMembership(t, store, shared, userID, "active")
			if operator {
				next = orgprovisioning.Merge(failed, orgprovisioning.Transition{
					State: billingcontract.ProvisioningRequested,
				}, time.Now(), time.Now().Add(time.Hour))
				if _, ok, err := store.TransitionProvisioningIntent(ctx, failed.ID, next, failed.StateVersion); err != nil || !ok {
					t.Fatalf("operator retry: %v %v", ok, err)
				}
			} else if _, err := store.EnsureLiveProvisioningIntent(ctx, userID, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			person, _, err := store.FindUserByID(ctx, userID)
			if err != nil || person.ActiveOrganizationID != shared {
				t.Fatalf("retry lost shared context: %+v %v", person, err)
			}
		})
	}
}

func TestOnboardingApprovedInviteStillRequiresVerifiedEmail(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	person := identity.ExternalIdentity{Provider: "keycloak", Issuer: "test", Subject: "invitee", Email: "invitee@example.invalid"}
	user, err := store.UpsertUser(ctx, person)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO invite_requests(id, email, status) VALUES ('onboarding-invite', $1, 'approved')`, person.Email); err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.OnboardingEligible(ctx, user.ID); err != nil || eligible {
		t.Fatalf("unverified invitation admitted: %v %v", eligible, err)
	}
	person.EmailVerified = true
	if _, err := store.UpsertUser(ctx, person); err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.OnboardingEligible(ctx, user.ID); err != nil || !eligible {
		t.Fatalf("verified invitation refused: %v %v", eligible, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE invite_requests SET status = 'used' WHERE id = 'onboarding-invite'`); err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.OnboardingEligible(ctx, user.ID); err != nil || !eligible {
		t.Fatalf("consumed invitation refused: %v %v", eligible, err)
	}
}
