package rbac

// Can reports whether the snapshot grants the given permission at the
// given scope. Pure map lookup — safe to call thousands of times per
// request.
func (s *Snapshot) Can(scope Scope, permission string) bool {
	if s == nil {
		return false
	}
	bucket, ok := s.Permissions[scope.Key()]
	if !ok {
		return false
	}
	return bucket[permission]
}

// CanAny reports whether the snapshot grants any of the listed
// permissions at the given scope. Useful for "read OR admin" checks.
func (s *Snapshot) CanAny(scope Scope, permissions ...string) bool {
	if s == nil || len(permissions) == 0 {
		return false
	}
	bucket, ok := s.Permissions[scope.Key()]
	if !ok {
		return false
	}
	for _, p := range permissions {
		if bucket[p] {
			return true
		}
	}
	return false
}

// Resolve returns the user's highest-ranked role at the given scope.
// Returns the zero RoleName ("") when the user has no assignment there.
// Highest-wins among system roles; custom roles (rank 0) only win if no
// system role assignment exists at the scope.
func (s *Snapshot) Resolve(scope Scope) RoleName {
	if s == nil {
		return ""
	}
	var best RoleName
	bestRank := -1
	for _, a := range s.Assignments {
		if a.ScopeKind != scope.Kind {
			continue
		}
		if !scopeIDMatches(a.ScopeID, scope.ID) {
			continue
		}
		if rank := a.RoleName.Rank(); rank > bestRank {
			bestRank = rank
			best = a.RoleName
		}
	}
	return best
}

// HasMinimumRole returns true when the resolved role at the scope is at
// least min in rank. Custom roles never satisfy a minimum check (they
// have rank 0); use Can() for permission-level gates instead.
func (s *Snapshot) HasMinimumRole(scope Scope, min RoleName) bool {
	if !min.IsSystem() {
		return false
	}
	return s.Resolve(scope).Rank() >= min.Rank()
}

// AssignmentsAt returns all assignments matching the given scope. Used
// by the admin UI to render "who has access here?" tables.
func (s *Snapshot) AssignmentsAt(scope Scope) []Assignment {
	if s == nil {
		return nil
	}
	out := make([]Assignment, 0)
	for _, a := range s.Assignments {
		if a.ScopeKind != scope.Kind {
			continue
		}
		if !scopeIDMatches(a.ScopeID, scope.ID) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// Scopes returns the distinct (kind, id) tuples the user has any role
// at. Useful for "list teams I belong to" without a separate query.
func (s *Snapshot) Scopes() []Scope {
	if s == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(s.Assignments))
	out := make([]Scope, 0, len(s.Assignments))
	for _, a := range s.Assignments {
		sc := Scope{Kind: a.ScopeKind, ID: a.ScopeID}
		k := sc.Key()
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, sc)
	}
	return out
}

// scopeIDMatches handles the (NULL == NULL) case that normal pointer
// equality gets wrong.
func scopeIDMatches(a, b *uint) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
