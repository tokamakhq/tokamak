package contract

import "tokamak/contract/authz/delegation"

// DelegatedTokenClaims is the in-process alias for the verifier-side
// claim shape exposed by services/pkg/authz/delegation. Re-exporting here
// means internal callers don't need to import the pkg/ path directly,
// and a future rename of the underlying type stays a one-line change.
type DelegatedTokenClaims = delegation.Claims
