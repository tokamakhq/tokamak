package adminconfig

import (
	"testing"
	"tokamak/contract/configenv"
)

func TestEnvironmentPairsCheckEveryObservedReplica(t *testing.T) {
	reports := []ObservedReport{
		{Report: configenv.Report{Rows: []configenv.ReportRow{{Name: "sender", Fingerprints: []string{"current"}}}}},
		{Report: configenv.Report{Rows: []configenv.ReportRow{{Name: "receiver", Fingerprints: []string{"current", "previous"}}}}},
	}
	if pairStatus(reports, "sender", "receiver", false) != "matches-observed-pods" {
		t.Fatal("rotation overlap should be accepted")
	}
	reports = append(reports, ObservedReport{Report: configenv.Report{Rows: []configenv.ReportRow{{Name: "receiver", Fingerprints: []string{"previous"}}}}})
	if pairStatus(reports, "sender", "receiver", false) != "mismatch" {
		t.Fatal("one mismatching replica was hidden")
	}
	reports[2].Stale = true
	if pairStatus(reports, "sender", "receiver", false) != "matches-observed-pods" {
		t.Fatal("stale report treated as current")
	}
	if pairStatus(reports, "sender", "absent", false) != "unknown" {
		t.Fatal("missing peer called a match")
	}
	if pairStatus(reports, "sender", "receiver", true) != "mismatch" {
		t.Fatal("identical rotation pair accepted")
	}
}

func TestReadOnlyPeerValuesRequireFreshAgreement(t *testing.T) {
	first, second := "one", "two"
	entries := []AdminConfigEntry{{Service: "auth", RuntimeName: "URL", DefaultValue: "default"}}
	reports := []ObservedReport{{Report: configenv.Report{Service: "auth", Rows: []configenv.ReportRow{{Name: "URL", Value: &first}}}}}
	ApplyPeerReports(entries, reports)
	if entries[0].Status != "reported" || entries[0].ConfigValue != first {
		t.Fatal("reported value missing")
	}
	reports = append(reports, ObservedReport{Report: configenv.Report{Service: "auth", Rows: []configenv.ReportRow{{Name: "URL", Value: &second}}}})
	ApplyPeerReports(entries, reports)
	if entries[0].Status != "mixed" {
		t.Fatal("mixed pods hidden")
	}
	ApplyPeerReports(entries, nil)
	if entries[0].Status != "unobserved" {
		t.Fatal("missing report replaced with guessed default")
	}
}
