package organizationrepo

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/orgdomain"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/migrations"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func enrollmentTestRepository(t *testing.T) (*PostgresRepository, *gorm.DB, string) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	schema := "onboarding_" + uuid.New().String()[:8]
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE"); sqlDB, _ := admin.DB(); _ = sqlDB.Close() })
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB, _ := db.DB(); _ = sqlDB.Close() })
	migration, err := migrations.FS.ReadFile("000001_baseline.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(strings.ReplaceAll(string(migration), "{{SCHEMA}}", schema)).Error; err != nil {
		t.Fatal(err)
	}
	// organization_members.user_id is a real foreign key in the full schema.
	if err := db.Exec(`INSERT INTO users (id, issuer, subject, email) VALUES
		(9, 't', 'u9', 'u9@example.test'), (42, 't', 'u42', 'u42@example.test')`).Error; err != nil {
		t.Fatal(err)
	}
	repo := NewPostgresRepository(transaction.NewDatabase(db))
	return repo, db, schema
}

// claimDomain inserts a domain claim for org in the given state.
func claimDomain(t *testing.T, db *gorm.DB, orgID uint, domain string, verified, autoJoin bool) {
	t.Helper()
	status, verifiedAt := "pending", "NULL"
	if verified {
		status, verifiedAt = "verified", "now()"
	}
	if err := db.Exec(`INSERT INTO organization_domains (public_id, organization_id, domain, status, verification_token, auto_join, verified_at)
		VALUES (?, ?, ?, ?, 'token', ?, `+verifiedAt+`)`, "odom_"+uuid.New().String()[:16], orgID, domain, status, autoJoin).Error; err != nil {
		t.Fatal(err)
	}
}

func TestEnrollmentTransactionRechecksDomainAndPreservesConcurrentRole(t *testing.T) {
	repo, db, _ := enrollmentTestRepository(t)
	org := dbschema.Organization{PublicID: "org_0000000000000001", Name: "Test", Slug: "test", AllowedEmailDomains: dbschema.StringSliceJSON{}}
	if err := db.Create(&org).Error; err != nil {
		t.Fatal(err)
	}
	claimDomain(t, db, org.ID, "example.invalid", true, true)
	member := func() *organization.Member {
		return &organization.Member{PublicID: organization.NewPublicID(organization.MemberPublicIDPrefix), OrganizationID: org.ID, UserID: 42, Role: organization.RoleMember, JoinedAt: time.Now()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	inserted, err := repo.EnrollOrganizationMember(ctx, member(), "person@example.invalid", func(context.Context) error { return errors.New("outbox unavailable") })
	if err == nil || inserted {
		t.Fatal("outbox failure must roll back")
	}
	var count int64
	db.Model(&dbschema.OrganizationMember{}).Count(&count)
	if count != 0 {
		t.Fatal("membership committed without outbox")
	}
	tx := db.Begin()
	if err := tx.Exec("UPDATE organization_domains SET auto_join = false WHERE organization_id = ?", org.ID).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		added, err := repo.EnrollOrganizationMember(ctx, member(), "person@example.invalid", func(context.Context) error { return errors.New("must not publish after domain removal") })
		if added {
			err = errors.New("enrolled against stale domain")
		}
		done <- err
	}()
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE organization_domains SET auto_join = true WHERE organization_id = ?", org.ID).Error; err != nil {
		t.Fatal(err)
	}
	tx = db.Begin()
	adminMember := dbschema.OrganizationMemberDtoE(member())
	adminMember.Role = "admin"
	if err := tx.Create(adminMember).Error; err != nil {
		t.Fatal(err)
	}
	go func() {
		added, err := repo.EnrollOrganizationMember(ctx, member(), "person@example.invalid", func(context.Context) error { return errors.New("must not publish a demotion") })
		if added {
			err = errors.New("replaced existing member")
		}
		done <- err
	}()
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var persisted dbschema.OrganizationMember
	if err := db.First(&persisted).Error; err != nil || persisted.Role != "admin" {
		t.Fatalf("role changed: %+v %v", persisted, err)
	}
}

func TestDomainCandidatesRequireVerifiedAutoJoinDomain(t *testing.T) {
	repo, db, _ := enrollmentTestRepository(t)
	archived := time.Now()
	// The legacy allow-list column no longer grants anything: every org below
	// lists example.invalid there, and only the claims decide.
	orgs := []dbschema.Organization{
		{PublicID: "org_0000000000000001", Name: "Match", Slug: "match"},
		{PublicID: "org_0000000000000002", Name: "Pending", Slug: "pending"},
		{PublicID: "org_0000000000000003", Name: "NoAutoJoin", Slug: "no-auto-join"},
		{PublicID: "org_0000000000000004", Name: "Personal", Slug: "personal", IsPersonal: true},
		{PublicID: "org_0000000000000005", Name: "Archived", Slug: "archived", ArchivedAt: &archived},
		{PublicID: "org_0000000000000006", Name: "Subdomain", Slug: "subdomain"},
		{PublicID: "org_0000000000000007", Name: "ListedOnly", Slug: "listed-only"},
	}
	for i := range orgs {
		orgs[i].AllowedEmailDomains = dbschema.StringSliceJSON{"example.invalid"}
		if err := db.Create(&orgs[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	claimDomain(t, db, orgs[0].ID, "example.invalid", true, true)
	claimDomain(t, db, orgs[1].ID, "example.invalid", false, false)
	claimDomain(t, db, orgs[2].ID, "other.invalid", true, false)
	claimDomain(t, db, orgs[3].ID, "personal.invalid", true, true)
	claimDomain(t, db, orgs[4].ID, "archived.invalid", true, true)
	claimDomain(t, db, orgs[5].ID, "sub.example.invalid", true, true)

	rows, err := repo.ListOrganizationsByEmailDomain(context.Background(), "example.invalid")
	if err != nil || len(rows) != 1 || rows[0].Name != "Match" {
		t.Fatalf("domain candidates=%+v err=%v", rows, err)
	}
	for _, domain := range []string{"other.invalid", "personal.invalid", "archived.invalid"} {
		if rows, err := repo.ListOrganizationsByEmailDomain(context.Background(), domain); err != nil || len(rows) != 0 {
			t.Fatalf("%s candidates=%+v err=%v", domain, rows, err)
		}
	}
	member := &organization.Member{PublicID: organization.NewPublicID(organization.MemberPublicIDPrefix), OrganizationID: orgs[6].ID, UserID: 9, Role: organization.RoleMember, JoinedAt: time.Now()}
	added, err := repo.EnrollOrganizationMember(context.Background(), member, "person@example.invalid", func(context.Context) error { return nil })
	if err != nil || added {
		t.Fatalf("listed-only org enrolled: added=%v err=%v", added, err)
	}
}

func TestDomainClaimsOneVerifiedOwner(t *testing.T) {
	repo, db, _ := enrollmentTestRepository(t)
	ctx := context.Background()
	a := dbschema.Organization{PublicID: "org_000000000000000a", Name: "A", Slug: "a"}
	b := dbschema.Organization{PublicID: "org_000000000000000b", Name: "B", Slug: "b"}
	for _, o := range []*dbschema.Organization{&a, &b} {
		if err := db.Create(o).Error; err != nil {
			t.Fatal(err)
		}
	}
	claim := func(org uint) *orgdomain.Domain {
		d := &orgdomain.Domain{PublicID: "odom_" + uuid.New().String()[:16], OrganizationID: org, Domain: "acme.invalid", Status: orgdomain.StatusPending, Method: orgdomain.MethodDNSTXT, Token: "t"}
		if err := repo.CreateDomain(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	da, dbClaim := claim(a.ID), claim(b.ID)
	if err := repo.CreateDomain(ctx, &orgdomain.Domain{PublicID: "odom_dup", OrganizationID: a.ID, Domain: "acme.invalid", Status: orgdomain.StatusPending, Method: orgdomain.MethodDNSTXT, Token: "t"}); !errors.Is(err, orgdomain.ErrExists) {
		t.Fatalf("duplicate claim: %v", err)
	}
	if err := repo.MarkDomainVerified(ctx, da.ID, orgdomain.MethodDNSTXT, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkDomainVerified(ctx, dbClaim.ID, orgdomain.MethodDNSTXT, time.Now()); !errors.Is(err, orgdomain.ErrClaimed) {
		t.Fatalf("second verified owner: %v", err)
	}
	if taken, err := repo.DomainVerifiedElsewhere(ctx, "acme.invalid", b.ID); err != nil || !taken {
		t.Fatalf("verified elsewhere = %v, %v", taken, err)
	}
	if err := repo.SetDomainAutoJoin(ctx, dbClaim.ID, true); !errors.Is(err, orgdomain.ErrNotVerified) {
		t.Fatalf("auto-join on pending claim: %v", err)
	}
	bad, err := repo.SetAutoJoinDomains(ctx, a.ID, []string{"acme.invalid", "nope.invalid"})
	if err != nil || len(bad) != 1 || bad[0] != "nope.invalid" {
		t.Fatalf("unverified list = %v, %v", bad, err)
	}
	if got, _ := repo.ListAutoJoinDomains(ctx, a.ID); len(got) != 0 {
		t.Fatalf("refused update changed auto-join: %v", got)
	}
	if bad, err := repo.SetAutoJoinDomains(ctx, a.ID, []string{"acme.invalid"}); err != nil || len(bad) != 0 {
		t.Fatalf("set auto-join: %v %v", bad, err)
	}
	if got, _ := repo.ListAutoJoinDomains(ctx, a.ID); len(got) != 1 || got[0] != "acme.invalid" {
		t.Fatalf("auto-join domains = %v", got)
	}
	current, err := repo.GetDomain(ctx, a.ID, da.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-time.Hour)
	if applied, err := repo.UnverifyDomain(ctx, da.ID, &stale, time.Now(), "record missing"); err != nil || applied {
		t.Fatalf("unverify against a stale check applied=%v err=%v", applied, err)
	}
	if applied, err := repo.RecordDomainCheck(ctx, da.ID, &stale, time.Now(), "late failure", &stale); err != nil || applied {
		t.Fatalf("record against a stale check applied=%v err=%v", applied, err)
	}
	if applied, err := repo.UnverifyDomain(ctx, da.ID, current.LastCheckedAt, time.Now(), "record missing"); err != nil || !applied {
		t.Fatalf("unverify applied=%v err=%v", applied, err)
	}
	if got, _ := repo.ListAutoJoinDomains(ctx, a.ID); len(got) != 0 {
		t.Fatalf("unverify must stop auto-join: %v", got)
	}
	if err := repo.MarkDomainVerified(ctx, dbClaim.ID, orgdomain.MethodDNSTXT, time.Now()); err != nil {
		t.Fatalf("freed domain verify: %v", err)
	}
	due, err := repo.ListDomainsDueForRecheck(ctx, time.Now().Add(time.Minute), 10)
	if err != nil || len(due) != 1 || due[0].ID != dbClaim.ID {
		t.Fatalf("due = %+v %v", due, err)
	}
	if ok, err := repo.DomainClaimEligible(ctx, a.ID); err != nil || !ok {
		t.Fatalf("eligible = %v %v", ok, err)
	}
}

func TestOrganizationDomainLockSerializes(t *testing.T) {
	repo, _, _ := enrollmentTestRepository(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan time.Time, 1)
	go func() {
		_ = repo.WithOrganizationDomainLock(ctx, 7, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	go func() {
		_ = repo.WithOrganizationDomainLock(ctx, 7, func(context.Context) error {
			done <- time.Now()
			return nil
		})
	}()
	// Another organization is not blocked.
	if err := repo.WithOrganizationDomainLock(ctx, 8, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("second holder entered while the first held the lock")
	case <-time.After(300 * time.Millisecond):
	}
	released := time.Now()
	close(release)
	if entered := <-done; entered.Before(released) {
		t.Fatal("second holder did not wait for the first")
	}
}
