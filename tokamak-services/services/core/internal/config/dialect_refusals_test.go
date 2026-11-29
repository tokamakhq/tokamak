package config

import "testing"

func TestValidateDialectRefusalRoutes(t *testing.T) {
	for _, ok := range [][]string{nil, {""}, {"messages"}, {"chat", "Responses"}, {" all "}} {
		if err := validateDialectRefusalRoutes(ok); err != nil {
			t.Errorf("%q: unexpected error %v", ok, err)
		}
	}
	for _, bad := range [][]string{{"message"}, {"chat", "images"}, {"systemone"}} {
		if err := validateDialectRefusalRoutes(bad); err == nil {
			t.Errorf("%q: want an error for an unknown route", bad)
		}
	}
}
