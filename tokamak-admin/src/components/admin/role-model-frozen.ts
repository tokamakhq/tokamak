/**
 * The role model is frozen.
 *
 * Phase 2 of tokamak-services/docs/plans/tenancy-and-access-control.md fixes the role set to a
 * closed enum. Auth now refuses custom-role creation, system-role inheritance
 * and scope-role attachment with HTTP 409 `role_model_frozen`.
 *
 * The UI must stop offering those actions in the same change. Otherwise it
 * advertises a button whose only possible outcome is an error — the exact
 * "a name with no mechanism" pattern the plan exists to remove, just pointed
 * the other way.
 *
 * This is a constant rather than a feature flag on purpose. A flag would imply
 * the freeze is reversible per-deployment; it is not. It is a property of the
 * server, and when Phase 7 drops the underlying tables the affordances have to
 * be gone already — the RBAC admin API is backed by exactly those tables, so
 * retiring the surface must PRECEDE the drop, not follow it.
 */
export const ROLE_MODEL_FROZEN = true;

/** Shown wherever an authoring affordance used to be. */
export const ROLE_MODEL_FROZEN_NOTICE =
  "Roles are a fixed set: Platform Admin, and Owner / Admin / Billing Admin / Member per organization, with Owner / Admin / Member per team. Custom roles, role inheritance and scope-wide role grants are no longer accepted — across five organizations and 112 memberships none was ever created. Assign an existing role to a member instead.";
