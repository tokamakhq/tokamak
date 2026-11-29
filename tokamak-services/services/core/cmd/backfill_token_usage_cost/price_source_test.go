package main

import "testing"

func TestTheBackfillIsLegacyOnly(t *testing.T) {
	for _, v := range []string{"", "legacy", "shadow", "unknown"} {
		if err := refuseUnlessLegacy(v); err != nil {
			t.Fatalf("%q: %v", v, err)
		}
	}
	for _, v := range []string{"offerings", " OFFERINGS "} {
		if err := refuseUnlessLegacy(v); err == nil {
			t.Fatalf("%q: the backfill must refuse once prices come from offerings", v)
		}
	}
}
