package rbac

import "time"

// Exported snapshot constructors for callers that source permission data
// from OUTSIDE the core rbac engine (the auth service's permission
// snapshot). They mirror the private emptySnapshot / apiKeySnapshot
// builders in service.go exactly, so swapping the snapshot SOURCE never
// changes the snapshot SHAPE downstream helpers operate on.

// NewEmptySnapshot returns the snapshot served to anonymous / pre-auth
// callers and used as the availability-over-consistency fallback when
// the snapshot source errors. Same shape as service.go's emptySnapshot.
func NewEmptySnapshot(userID uint, isAPIKey bool) *Snapshot {
	return &Snapshot{
		UserID:      userID,
		IsAPIKey:    isAPIKey,
		Assignments: []Assignment{},
		Permissions: map[string]map[string]bool{},
		LoadedAt:    time.Now(),
	}
}

// NewAPIKeySnapshot mirrors the legacy "API keys collapse to Member"
// guarantee — the exact permission set of service.go's apiKeySnapshot.
// It deliberately grants the platform-scope Member permission set and
// nothing else. It is the answer for a key with no organization to act as;
// a bound key gets NewAPIKeySnapshotForOrg, which keeps this platform set
// and adds the owner's standing in that one organization.
func NewAPIKeySnapshot(userID uint) *Snapshot {
	return &Snapshot{
		UserID:      userID,
		IsAPIKey:    true,
		Assignments: []Assignment{},
		Permissions: map[string]map[string]bool{
			(Scope{Kind: ScopePlatform}).Key(): {
				"platform.organization.view":      true,
				"platform.projects.view_assigned": true,
			},
		},
		LoadedAt: time.Now(),
	}
}

// NewAPIKeySnapshotForOrg is the snapshot for an API key acting as one
// organization: the legacy platform Member set, plus the key owner's
// effective permissions in that organization, copied from auth's snapshot.
//
// Why the org bucket is copied at all. Enforcement never used the two-grant
// snapshot for organization routes: the gateway asks auth, auth resolves the
// key's OWNER and binds the check to the key's organization, and the
// delegation token carries the matched permission into core
// (delegationGrants). So a bound key could read its organization's billing
// while /v1/me/permissions — this snapshot — said it held no organization
// scope at all, and the web app, which trusts the snapshot, drew a "you cannot
// view this organization's billing" banner over data the API would have
// returned. The snapshot now says what enforcement does.
//
// Why only that one bucket. The key is bound to a single organization, so
// the owner's standing in other organizations is not the key's; team buckets
// are left out because a key has no team of its own (the "api_key principal
// kind" assignment is still the way to grant one). The platform bucket stays
// the Member set on purpose: a key must not inherit its owner's platform
// administration, whatever auth's snapshot says about the owner.
func NewAPIKeySnapshotForOrg(userID, orgID uint, owner map[string]map[string]bool, version int) *Snapshot {
	snap := NewAPIKeySnapshot(userID)
	snap.Version = version
	if orgID == 0 || owner == nil {
		return snap
	}
	key := (Scope{Kind: ScopeOrg, ID: &orgID}).Key()
	grants, ok := owner[key]
	if !ok || len(grants) == 0 {
		return snap
	}
	bucket := make(map[string]bool, len(grants))
	for perm, allowed := range grants {
		bucket[perm] = allowed
	}
	snap.Permissions[key] = bucket
	return snap
}

// NewSnapshotFromPermissions builds a snapshot from an externally
// computed effective-permission map (auth's permission snapshot). Keys
// must be Scope.Key() format ("platform:", "org:5", "team:77") — the
// format auth already emits. Assignments are empty by design: the auth
// snapshot carries effective permissions only, and every live check
// helper (Can / CanAny and the middleware Snapshot* helpers) resolves
// through the Permissions table.
func NewSnapshotFromPermissions(userID uint, permissions map[string]map[string]bool, version int) *Snapshot {
	if permissions == nil {
		permissions = map[string]map[string]bool{}
	}
	return &Snapshot{
		UserID:      userID,
		IsAPIKey:    false,
		Assignments: []Assignment{},
		Permissions: permissions,
		LoadedAt:    time.Now(),
		Version:     version,
	}
}
