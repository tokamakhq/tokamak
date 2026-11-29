package models

import "testing"

// A provider registered without auto_enable_new_models gets it off, so its
// synced models arrive inactive; an explicit value is kept.
func TestRegisterProviderAutoEnableDefaultsOff(t *testing.T) {
	if registerAutoEnableNewModels(nil) {
		t.Error("auto_enable_new_models must default to false for a registered provider")
	}
	on, off := true, false
	if !registerAutoEnableNewModels(&on) {
		t.Error("an explicit true must be kept")
	}
	if registerAutoEnableNewModels(&off) {
		t.Error("an explicit false must be kept")
	}
}
