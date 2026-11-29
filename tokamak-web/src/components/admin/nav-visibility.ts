// Pure permission-gating for the admin section nav. Extracted from
// admin-layout so it can be unit-tested without rendering the whole layout
// (and its heavy component graph).

export interface NavPermissionItem {
  // When set, the section is visible only if the caller holds ANY of these
  // permissions. The org-scoped admin resources list both the platform
  // `admin.*` permission and the matching `org.*` permission, so platform
  // admins and an org's own admins both see them. When unset, the section is
  // always visible.
  permissions?: string[];
}

// filterByPermissions returns the subset of items the caller may see.
//
// Rules:
//   - A section with no `permissions` is always visible.
//   - A section with `permissions` is visible when the caller holds ANY of them.
//   - Fail-open: an empty permission set (platform access not yet loaded) shows
//     every section. The backend remains the enforcement boundary — every
//     /v1/admin/* call is authorized server-side — so showing a section the
//     caller can't actually use is only a transient UX nicety, never a security
//     decision.
export function filterByPermissions<T extends NavPermissionItem>(
  items: T[],
  permissions: ReadonlySet<string>,
): T[] {
  if (permissions.size === 0) return items;
  return items.filter(
    (item) =>
      !item.permissions || item.permissions.some((p) => permissions.has(p)),
  );
}
