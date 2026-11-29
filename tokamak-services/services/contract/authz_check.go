package contract

// AuthorizationCheckRequest is the Gateway -> Auth permission-check contract.
// It is deliberately small: Gateway resolves the route policy/scope, while Auth
// decides whether the current caller is allowed at that scope.
type AuthorizationCheckRequest struct {
	Service        Service  `json:"service"`
	Method         string   `json:"method"`
	Path           string   `json:"path"`
	Permission     string   `json:"permission,omitempty"`
	Scope          ScopeRef `json:"scope"`
	OrganizationID int64    `json:"organization_id,omitempty"`
	ParentTeamID   int64    `json:"parent_team_id,omitempty"`
	Permissions    []string `json:"permissions,omitempty"`
}

// AuthorizationCheckResponse is returned by tokamak-auth after evaluating the
// caller identity and RBAC snapshot.
type AuthorizationCheckResponse struct {
	Allowed         bool     `json:"allowed"`
	Reason          string   `json:"reason,omitempty"`
	Permission      string   `json:"permission,omitempty"`
	Permissions     []string `json:"permissions,omitempty"`
	SnapshotVersion int64    `json:"snapshot_version,omitempty"`
	OrganizationID  int64    `json:"organization_id,omitempty"`
}
