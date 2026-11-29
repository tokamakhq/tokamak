package organization

import "context"

// actorContextKey carries the acting principal for lifecycle-fact attribution.
type actorContextKey struct{}

// WithActor tags a context with the principal performing an organization
// lifecycle change.
//
// WHY A CONTEXT VALUE RATHER THAN A PARAMETER. A0 BS-16 lists `actor` (and
// `created_by`) as minimum payload fields on the lifecycle events billing
// consumes, so the value has to reach the domain somehow. The alternative —
// adding an actor parameter to CreateOrganization, UpdateOrganization,
// ArchiveOrganization and UnarchiveOrganization — changes four public domain
// signatures and every one of their callers and tests, on an admin surface this
// PR otherwise does not touch. That is a large, unrelated diff for one string.
//
// The actor is genuinely ambient: it is a property of the REQUEST, identical for
// every write the request performs, and the domain neither branches on it nor
// validates it. Threading it as a parameter would state it four times to say the
// same thing once.
//
// The cost is that a caller can forget it, and the mitigation is that forgetting
// is VISIBLE rather than silent: the emitted event carries "unattributed"
// (ActorUnknown) rather than an empty string, so an unattributed lifecycle change
// is greppable in billing's own audit trail instead of looking like a field
// nobody populated.
func WithActor(ctx context.Context, actor string) context.Context {
	if actor == "" {
		return ctx
	}
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorUnknown is what an unattributed lifecycle change records.
//
// It is a sentinel rather than "" so the two cases stay distinguishable in
// billing's audit trail: a field nobody set, versus a change nobody can be held
// to. The second is a real state — a migration, a background repair, a system
// bootstrap — and pretending it is the first hides it.
const ActorUnknown = "unattributed"

// actorFrom reads the acting principal, or ActorUnknown.
func actorFrom(ctx context.Context) string {
	if ctx == nil {
		return ActorUnknown
	}
	if v, ok := ctx.Value(actorContextKey{}).(string); ok && v != "" {
		return v
	}
	return ActorUnknown
}
