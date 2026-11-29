import {
  rbacService,
  type RBACPermission,
  type RBACRole,
  type RBACRoleDetail,
  type RBACRoleHierarchyRef,
  type ScopeKind,
} from "@/services/rbac-service";

export type RoleTreeNodeData = {
  role: RBACRole;
  depth: number;
  children: RoleTreeNodeData[];
};

export const SCOPE_LABEL: Record<ScopeKind, string> = {
  platform: "Platform",
  org: "Organization",
};

export function groupBy<T, K>(arr: T[], key: (t: T) => K): Map<K, T[]> {
  const out = new Map<K, T[]>();
  for (const item of arr) {
    const k = key(item);
    const list = out.get(k) ?? [];
    list.push(item);
    out.set(k, list);
  }
  return out;
}

export function rolePermissionCounts(role: RBACRole, detail?: RBACRoleDetail) {
  const direct = detail?.direct_permission_ids?.length ?? role.PermissionIDs?.length ?? 0;
  const effective = detail?.effective_permission_ids?.length ?? direct;
  return { direct, inherited: Math.max(effective - direct, 0), effective };
}

export function rolePermissionChips(
  role: RBACRole,
  detail: RBACRoleDetail | undefined,
  permissions: RBACPermission[],
) {
  const byID = new Map(permissions.map((permission) => [permission.ID, permission]));
  const directIDs = detail?.direct_permission_ids ?? role.PermissionIDs ?? [];
  const effectiveIDs = detail?.effective_permission_ids ?? directIDs;
  const direct = new Set(directIDs);
  return effectiveIDs
    .map((id) => {
      const permission = byID.get(id);
      return {
        id,
        name: permission?.Name ?? `permission #${id}`,
        inherited: !direct.has(id),
      };
    })
    .sort((a, b) => a.name.localeCompare(b.name));
}

export function cloneRoleMachineName(role: RBACRole, roles: RBACRole[]): string {
  const base = `copy_of_${slugRoleName(String(role.Name))}`;
  const existing = new Set(
    roles.map((candidate) =>
      roleIdentityKey(
        candidate.ScopeKind,
        candidate.OrganizationID,
        String(candidate.Name),
      ),
    ),
  );
  let candidate = base;
  let suffix = 2;
  while (
    existing.has(roleIdentityKey(role.ScopeKind, role.OrganizationID, candidate))
  ) {
    candidate = `${base}_${suffix}`;
    suffix += 1;
  }
  return candidate;
}

export function slugRoleName(value: string): string {
  return (
    value
      .trim()
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "_")
      .replace(/^_+|_+$/g, "") || "role"
  );
}

export function roleIdentityKey(
  scope: ScopeKind,
  organizationID: number | null,
  name: string,
): string {
  return `${scope}:${organizationID ?? ""}:${name.toLowerCase()}`;
}

export async function findRoleNameCollision(
  scope: ScopeKind,
  organizationID: number | undefined,
  name: string,
): Promise<RBACRole | null> {
  const roles = await rbacService.listRoles({
    scope_kind: scope,
    organization_id: organizationID,
    name,
  });
  return (
    roles.find(
      (role) =>
        role.ScopeKind === scope &&
        String(role.Name).trim().toLowerCase() === name.toLowerCase(),
    ) ?? null
  );
}

export function roleCollisionMessage(role: RBACRole, name: string): string {
  const roleLabel = role.DisplayName || String(role.Name);
  const scopeLabel = SCOPE_LABEL[role.ScopeKind].toLowerCase();
  return `A ${scopeLabel} role named "${name}" already exists (${roleLabel}). Use a different machine name.`;
}

export function buildRoleTree(
  roles: RBACRole[],
  details: Map<number, RBACRoleDetail>,
): RoleTreeNodeData[] {
  const rolesByID = new Map(roles.map((role) => [role.ID, role]));
  const children = new Map<number, RBACRole[]>();
  const childIDs = new Set<number>();

  for (const role of roles) {
    const detail = details.get(role.ID);
    for (const parent of detail?.inherits_from ?? []) {
      if (!rolesByID.has(parent.role_id)) continue;
      const list = children.get(parent.role_id) ?? [];
      list.push(role);
      children.set(parent.role_id, list);
      childIDs.add(role.ID);
    }
  }

  const roots = roles.filter((role) => !childIDs.has(role.ID));
  const build = (
    role: RBACRole,
    depth: number,
    path: Set<number>,
  ): RoleTreeNodeData => {
    const nextPath = new Set(path);
    nextPath.add(role.ID);
    const nested = (children.get(role.ID) ?? [])
      .filter((child) => !nextPath.has(child.ID))
      .map((child) => build(child, depth + 1, nextPath));
    return { role, depth, children: nested };
  };

  return roots.map((role) => build(role, 0, new Set()));
}

export function descendantRoleIDs(
  roleID: number,
  roles: RBACRole[],
  details: Map<number, RBACRoleDetail>,
): Set<number> {
  const children = new Map<number, number[]>();
  for (const role of roles) {
    const detail = details.get(role.ID);
    for (const parent of detail?.inherits_from ?? []) {
      const list = children.get(parent.role_id) ?? [];
      list.push(role.ID);
      children.set(parent.role_id, list);
    }
  }
  const out = new Set<number>();
  const visit = (id: number) => {
    for (const child of children.get(id) ?? []) {
      if (out.has(child)) continue;
      out.add(child);
      visit(child);
    }
  };
  visit(roleID);
  return out;
}

export function refLabel(ref: RBACRoleHierarchyRef): string {
  return ref.display_name || String(ref.role_name);
}

export function viaLabel(via: RBACRoleHierarchyRef[]): string {
  return via.map(refLabel).join(" -> ");
}
