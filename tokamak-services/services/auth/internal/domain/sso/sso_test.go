package sso

import (
	"context"
	"errors"
	"testing"
)

type mem struct {
	conns   []*Connection
	history map[string][]string
}

func (m *mem) GetSSOConnectionByOrganization(_ context.Context, org int64) (*Connection, error) {
	for _, c := range m.conns {
		if c.OrganizationID == org {
			return c, nil
		}
	}
	return nil, nil
}
func (m *mem) GetSSOConnectionByAlias(_ context.Context, alias string) (*Connection, error) {
	for _, c := range m.conns {
		if c.Alias == alias {
			return c, nil
		}
	}
	return nil, nil
}
func (m *mem) GetSSOConnectionByDomain(_ context.Context, domain string) (*Connection, error) {
	for _, c := range m.conns {
		if c.HasDomain(domain) {
			return c, nil
		}
	}
	return nil, nil
}
func (m *mem) SaveSSOConnection(context.Context, *Connection) error          { return nil }
func (m *mem) DeleteSSOConnection(context.Context, int64) error              { return nil }
func (m *mem) RemoveSSODomain(context.Context, int64, string) error          { return nil }
func (m *mem) AnySSOProvenance(context.Context) (bool, error)                { return len(m.history) > 0, nil }
func (m *mem) RecordSSOAliasDomains(context.Context, string, []string) error { return nil }
func (m *mem) SSOAliasDomains(_ context.Context, alias string) ([]string, error) {
	return m.history[alias], nil
}

func TestCheckLogin(t *testing.T) {
	ctx := context.Background()
	acme := &Connection{OrganizationID: 7, Alias: AliasFor(7), Domains: []string{"acme.test"}, Enabled: true}
	store := &mem{conns: []*Connection{acme}}

	cases := []struct {
		name, email, idp  string
		enforced, enabled bool
		want              error
	}{
		{"own domain through own IdP", "alice@acme.test", "tokamak-org-7", false, true, nil},
		{"case-insensitive domain", "Alice@ACME.test", "tokamak-org-7", false, true, nil},
		{"foreign email through own IdP", "ceo@victim.test", "tokamak-org-7", false, true, ErrDomainMismatch},
		{"unknown connection alias", "alice@acme.test", "tokamak-org-99", false, true, ErrDomainMismatch},
		{"disabled connection", "alice@acme.test", "tokamak-org-7", false, false, ErrDomainMismatch},
		{"no email from IdP", "", "tokamak-org-7", false, true, ErrDomainMismatch},
		{"password sign-in, not enforced", "alice@acme.test", "", false, true, nil},
		{"password sign-in, enforced", "alice@acme.test", "", true, true, ErrRequired},
		{"google sign-in, enforced", "alice@acme.test", "google", true, true, ErrRequired},
		{"enforced but disabled", "alice@acme.test", "google", true, false, nil},
		{"other domain unaffected", "bob@other.test", "", true, true, nil},
	}
	for _, tc := range cases {
		acme.Enforced, acme.Enabled = tc.enforced, tc.enabled
		if err := CheckLogin(ctx, store, tc.email, tc.idp); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestEmailDomain(t *testing.T) {
	for in, want := range map[string]string{"A@B.test": "b.test", "a@": "", "@b.test": "", "a@b@c.test": "", "nope": ""} {
		if got := EmailDomain(in); got != want {
			t.Errorf("EmailDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckAccountProvenance(t *testing.T) {
	ctx := context.Background()
	// Org 7's connection once covered acme.test and acme.example; org 8's has
	// since been deleted, but its history stays.
	store := &mem{history: map[string][]string{AliasFor(7): {"acme.example", "acme.test"}, AliasFor(8): {"globex.test"}}}
	cases := []struct {
		name               string
		email              string
		linked, provenance []string
		want               error
	}{
		{"linked, foreign address", "mallory@victim.test", []string{"google", "tokamak-org-7"}, nil, ErrDomainMismatch},
		{"linked, own domain", "alice@acme.test", []string{"tokamak-org-7"}, nil, nil},
		{"linked, domain since dropped", "bob@acme.example", []string{"tokamak-org-7"}, nil, nil},
		{"created by a deleted connection, unlinked, foreign address", "trudy@victim.test", nil, []string{"tokamak-org-8"}, ErrDomainMismatch},
		{"created by a deleted connection, own domain", "gina@globex.test", nil, []string{"tokamak-org-8"}, nil},
		{"alias with no history", "x@acme.test", nil, []string{"tokamak-org-99"}, ErrDomainMismatch},
		{"created by one org, linked to another", "alice@acme.test", []string{"tokamak-org-7"}, []string{"tokamak-org-8"}, ErrDomainMismatch},
		{"platform provider only", "bob@gmail.com", []string{"google"}, nil, nil},
		{"not an org alias", "x@other.test", nil, []string{"something"}, nil},
		{"no links", "x@other.test", nil, nil, nil},
	}
	for _, tc := range cases {
		if err := CheckAccountProvenance(ctx, store, tc.email, tc.linked, tc.provenance); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}
