package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/emaillogin"
	"tokamak/auth/internal/domain/passwordauth"
)

type fakeOverrides struct {
	values map[string]bool
	err    error
	calls  int
}

func (f *fakeOverrides) ListSignInOverrides(context.Context) (map[string]bool, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]bool{}
	for k, v := range f.values {
		out[k] = v
	}
	return out, nil
}

func TestSignInPolicyEffectiveIsCapableAndOverrideElseDefault(t *testing.T) {
	ctx := context.Background()
	src := &fakeOverrides{values: map[string]bool{}}
	all := SignInSwitches{Password: true, EmailCode: true, SelfSignup: true}
	p := NewSignInPolicy(src, SignInSwitches{Password: true}, all, time.Hour)

	if got := p.Effective(ctx); got != (SignInSwitches{Password: true}) {
		t.Fatalf("env defaults apply with no override: %+v", got)
	}
	src.values["email_code"] = true
	src.values["password"] = false
	p.Invalidate()
	if got := p.Effective(ctx); got != (SignInSwitches{EmailCode: true}) {
		t.Fatalf("overrides win over the env default in both directions: %+v", got)
	}

	// A method the deployment cannot serve stays off, whatever is stored.
	limited := NewSignInPolicy(&fakeOverrides{values: map[string]bool{"email_code": true, "self_signup": true}},
		SignInSwitches{Password: true}, SignInSwitches{Password: true}, time.Hour)
	if got := limited.Effective(ctx); got != (SignInSwitches{Password: true}) {
		t.Fatalf("capability is a ceiling: %+v", got)
	}
}

func TestSignInPolicySelfSignupUsesEffectiveDefaultOverrideAndCapability(t *testing.T) {
	ctx := context.Background()
	source := &fakeOverrides{values: map[string]bool{"self_signup": false}}
	policy := NewSignInPolicy(source, SignInSwitches{SelfSignup: true}, SignInSwitches{SelfSignup: true}, time.Hour)
	if policy.Effective(ctx).SelfSignup {
		t.Fatal("an effective override must disable self-signup")
	}
	source.values = map[string]bool{}
	policy.Invalidate()
	if !policy.Effective(ctx).SelfSignup {
		t.Fatal("the effective default must enable self-signup")
	}
	policy = NewSignInPolicy(nil, SignInSwitches{SelfSignup: true}, SignInSwitches{SelfSignup: false}, time.Hour)
	if policy.Effective(ctx).SelfSignup {
		t.Fatal("an incapable self-signup method must stay disabled")
	}
}

func TestSignInPolicyCachesAndInvalidates(t *testing.T) {
	ctx := context.Background()
	src := &fakeOverrides{values: map[string]bool{}}
	p := NewSignInPolicy(src, SignInSwitches{}, SignInSwitches{Password: true}, time.Minute)
	for i := 0; i < 5; i++ {
		p.Effective(ctx)
	}
	if src.calls != 1 {
		t.Fatalf("reads within the TTL share one fetch, got %d", src.calls)
	}
	src.values["password"] = true
	if p.Effective(ctx).Password {
		t.Fatal("a cached policy must not see an unannounced write")
	}
	p.Invalidate()
	if !p.Effective(ctx).Password {
		t.Fatal("Invalidate makes the next read see the write")
	}
}

func TestSignInPolicyKeepsLastKnownOnError(t *testing.T) {
	ctx := context.Background()
	src := &fakeOverrides{values: map[string]bool{"password": false}}
	p := NewSignInPolicy(src, SignInSwitches{Password: true}, SignInSwitches{Password: true}, time.Millisecond)
	if p.Effective(ctx).Password {
		t.Fatal("override should switch password off")
	}
	src.err = errors.New("db down")
	time.Sleep(5 * time.Millisecond)
	if p.Effective(ctx).Password {
		t.Fatal("an outage must not flip a method back on")
	}
	cold := NewSignInPolicy(&fakeOverrides{err: errors.New("db down")}, SignInSwitches{Password: true}, SignInSwitches{Password: true}, time.Millisecond)
	if !cold.Effective(ctx).Password {
		t.Fatal("with nothing ever read, the env default applies")
	}
}

func TestSignInPolicyStateExplainsWhatIsMissing(t *testing.T) {
	p := NewSignInPolicy(nil, SignInSwitches{}, SignInSwitches{Password: true}, time.Hour)
	p.SetReasons(map[string]string{"email_code": "Email delivery is not configured.", "password": "ignored: capable"})
	st := p.State(context.Background())
	if st.NotConfigured["email_code"] == "" || st.NotConfigured["password"] != "" {
		t.Fatalf("only incapable switches carry a reason: %+v", st.NotConfigured)
	}
	var nilPolicy *SignInPolicy
	if nilPolicy.Effective(context.Background()) != (SignInSwitches{}) || nilPolicy.Capable() != (SignInSwitches{}) {
		t.Fatal("a nil policy is everything off")
	}
}

// The services consult the policy on every call, so a console change takes
// effect without a restart.
func TestPasswordServiceFollowsLiveSwitches(t *testing.T) {
	ctx := context.Background()
	svc, dir, _ := newPasswordTestService(t, true)
	dir.add("ann@example.com", "correct horse battery", true)
	src := &fakeOverrides{values: map[string]bool{}}
	policy := NewSignInPolicy(src, SignInSwitches{Password: true, SelfSignup: true},
		SignInSwitches{Password: true, SelfSignup: true}, time.Hour)
	svc.SetSwitches(policy)

	if _, err := svc.Login(ctx, "ann@example.com", "correct horse battery", ""); err != nil {
		t.Fatalf("on by default: %v", err)
	}
	src.values["password"] = false
	policy.Invalidate()
	if _, err := svc.Login(ctx, "ann@example.com", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrDisabled) {
		t.Fatalf("switched off in the console: %v", err)
	}
	if err := svc.ForgotPassword(ctx, "ann@example.com"); !errors.Is(err, passwordauth.ErrDisabled) {
		t.Fatalf("reset links stop with the method: %v", err)
	}
	if caps := svc.Capabilities(ctx); caps.Login || caps.Signup {
		t.Fatalf("capabilities follow the switch: %+v", caps)
	}

	src.values = map[string]bool{"self_signup": false}
	policy.Invalidate()
	if err := svc.Register(ctx, "new@example.com", "correct horse battery", "N"); !errors.Is(err, passwordauth.ErrSignupDisabled) {
		t.Fatalf("sign-up switched off: %v", err)
	}
}

func TestEmailCodeServiceFollowsLiveSwitches(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	f.dir.add("ann@example.com", "", true)
	src := &fakeOverrides{values: map[string]bool{}}
	policy := NewSignInPolicy(src, SignInSwitches{EmailCode: true}, SignInSwitches{EmailCode: true, SelfSignup: true}, time.Hour)
	f.svc.SetSwitches(policy)

	if _, err := f.svc.Start(ctx, "ann@example.com"); err != nil {
		t.Fatalf("on: %v", err)
	}
	if _, err := f.svc.Start(ctx, "new@example.com"); err != nil || len(f.mailer.sent) != 1 {
		t.Fatalf("sign-up is off by default, so an unknown address gets no email: %v %d", err, len(f.mailer.sent))
	}
	src.values["self_signup"] = true
	policy.Invalidate()
	if _, err := f.svc.Start(ctx, "new@example.com"); err != nil || len(f.mailer.sent) != 2 {
		t.Fatalf("sign-up switched on in the console: %v %d", err, len(f.mailer.sent))
	}

	// Switching the method off also stops redemption of a code already sent.
	src.values["email_code"] = false
	policy.Invalidate()
	issued := f.mailer.sent[0]
	if _, err := f.svc.Verify(ctx, issued.id, emaillogin.Guess{Code: issued.code}); !errors.Is(err, emaillogin.ErrDisabled) {
		t.Fatalf("switched off in the console: %v", err)
	}
	if f.svc.Enabled(ctx) {
		t.Fatal("Enabled follows the switch")
	}
}
