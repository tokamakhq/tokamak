package rbac

import "errors"

// Error sentinels shared by the auth-backed RBAC admin client and its
// handler consumers. The local RBAC engine is gone — auth is the single
// RBAC store — but the HTTP layer still maps these onto the same status
// codes (403 / 409 / 404) the legacy engine produced, and the forwarding
// client wraps auth's error codes back onto them so errors.Is contracts
// hold across the service boundary.

// ErrSystemRoleProtected is returned for mutations against rows where
// is_system=true. Callers should map it to HTTP 403.
var ErrSystemRoleProtected = errors.New("rbac: system role is protected")

// ErrOwnerFloorViolation is returned when a grant/revoke/update would
// leave a scope without a healthy owner. Callers map it to HTTP 409.
var ErrOwnerFloorViolation = errors.New("rbac: owner floor violation")

// ErrNotFound is returned by lookups that miss. Callers map it to 404.
var ErrNotFound = errors.New("rbac: not found")
