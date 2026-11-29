package config

import (
	"reflect"
	"testing"
)

func TestNormalizeLoginMethods(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, []string{"google"}},
		{[]string{""}, []string{"google"}},
		{[]string{" Microsoft ", "google", "MICROSOFT"}, []string{"microsoft", "google"}},
		{[]string{"microsoft"}, []string{"microsoft"}},
		{[]string{"none"}, []string{"none"}},
	}
	for _, tc := range cases {
		got, err := normalizeLoginMethods(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("normalizeLoginMethods(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range [][]string{
		{"google", "gogle"},
		// The Tokamak-served methods belong to the auth service, not this list.
		{"password"}, {"email_code"},
		{"none", "google"},
	} {
		if _, err := normalizeLoginMethods(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestParseLoginMethodsMatchesBoot(t *testing.T) {
	if got, err := ParseLoginMethods("google, microsoft"); err != nil || !reflect.DeepEqual(got, []string{"google", "microsoft"}) {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := ParseLoginMethods("google,saml"); err == nil {
		t.Fatal("the console must not store what boot would refuse")
	}
}
