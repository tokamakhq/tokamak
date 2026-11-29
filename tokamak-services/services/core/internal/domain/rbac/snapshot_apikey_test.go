package rbac

import "testing"

func orgKey(id uint) string { return (Scope{Kind: ScopeOrg, ID: &id}).Key() }

// TestNewAPIKeySnapshotForOrg_CopiesOnlyTheBoundOrg pins the shape: the
// platform bucket stays the Member set even when the owner is a platform
// admin, the bound organization's bucket is the owner's, and the owner's other
// organizations and teams are not the key's.
func TestNewAPIKeySnapshotForOrg_CopiesOnlyTheBoundOrg(t *testing.T) {
	owner := map[string]map[string]bool{
		(Scope{Kind: ScopePlatform}).Key(): {"admin.workspace.manage": true, "platform.organization.view": true},
		orgKey(1):                          {"org.billing.view": true, "org.billing.manage": true, "org.admin": true},
		orgKey(4):                          {"org.billing.view": true},
		"team:13":                          {"team.view": true},
	}
	snap := NewAPIKeySnapshotForOrg(23, 1, owner, 7)

	if !snap.IsAPIKey {
		t.Fatal("must stay an API-key snapshot")
	}
	if snap.Version != 7 {
		t.Errorf("version = %d, want 7", snap.Version)
	}
	platform := snap.Permissions[(Scope{Kind: ScopePlatform}).Key()]
	if platform["admin.workspace.manage"] {
		t.Error("a key must not inherit its owner's platform administration")
	}
	if !platform["platform.organization.view"] || !platform["platform.projects.view_assigned"] {
		t.Errorf("legacy platform Member set missing: %v", platform)
	}
	if got := snap.Permissions[orgKey(1)]; !got["org.billing.view"] || !got["org.admin"] {
		t.Errorf("bound org bucket not copied: %v", got)
	}
	if _, leaked := snap.Permissions[orgKey(4)]; leaked {
		t.Error("the owner's other organization must not be the key's")
	}
	if _, leaked := snap.Permissions["team:13"]; leaked {
		t.Error("team buckets are not the key's")
	}
	// The copy is a copy: mutating the snapshot must not reach the owner map.
	snap.Permissions[orgKey(1)]["org.billing.view"] = false
	if !owner[orgKey(1)]["org.billing.view"] {
		t.Error("snapshot aliased the owner's map")
	}
}

func TestNewAPIKeySnapshotForOrg_NoOrgOrNoBucketIsTheLegacySet(t *testing.T) {
	legacy := NewAPIKeySnapshot(23)
	for name, snap := range map[string]*Snapshot{
		"no org":    NewAPIKeySnapshotForOrg(23, 0, map[string]map[string]bool{orgKey(1): {"org.admin": true}}, 1),
		"nil owner": NewAPIKeySnapshotForOrg(23, 1, nil, 1),
		"no bucket": NewAPIKeySnapshotForOrg(23, 9, map[string]map[string]bool{orgKey(1): {"org.admin": true}}, 1),
	} {
		if len(snap.Permissions) != len(legacy.Permissions) {
			t.Errorf("%s: %d scope buckets, want the legacy %d", name, len(snap.Permissions), len(legacy.Permissions))
		}
	}
}
