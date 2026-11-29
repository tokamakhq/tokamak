// Centralized RBAC admin client. Wraps /v1/admin/rbac/* and the
// caller-self introspection at /v1/me/permissions.

import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// ── types ───────────────────────────────────────────────────────────

export type ScopeKind = "platform" | "org";

export type RoleName = "owner" | "admin" | "billing_admin" | "member" | string;

export type PrincipalKind = "user" | "api_key";

export interface RBACRole {
  ID: number;
  PublicID: string;
  Name: RoleName;
  DisplayName: string;
  Description: string;
  ScopeKind: ScopeKind;
  IsSystem: boolean;
  OrganizationID: number | null;
  PermissionIDs?: number[];
  CreatedAt: string;
  UpdatedAt: string;
}

export interface RBACRoleHierarchyRef {
  role_id: number;
  role_name: RoleName;
  display_name: string;
  scope_kind: ScopeKind;
}

export interface RBACRoleDetail extends RBACRole {
  inherits_from: RBACRoleHierarchyRef[];
  inherited_by: RBACRoleHierarchyRef[];
  direct_permission_ids: number[];
  effective_permission_ids: number[];
}

export interface RBACPermission {
  ID: number;
  PublicID: string;
  Name: string; // canonical "{scope}.{resource}.{action}"
  Description: string;
  ScopeKind: ScopeKind;
  Resource: string;
  Action: string;
  CallSiteCount?: number;
}

export interface RBACScopeRoleGrant {
  ID: number;
  PublicID: string;
  ScopeKind: ScopeKind;
  ScopeID: number | null;
  RoleID: number;
  RoleName: RoleName;
  GrantedByUserID?: number | null;
  GrantedAt: string;
  ExpiresAt?: string | null;
  Reason?: string | null;
}

export interface RBACAssignment {
  ID: number;
  PublicID: string;
  PrincipalKind: PrincipalKind;
  PrincipalID: number;
  RoleID: number;
  RoleName: RoleName;
  ScopeKind: ScopeKind;
  ScopeID: number | null;
  GrantedByUserID?: number | null;
  GrantedAt: string;
  ExpiresAt: string | null;
  Reason?: string | null;
}

export interface RBACEffectivePermission {
  AssignmentID: number;
  RoleID: number;
  RoleName: RoleName;
  ScopeKind: ScopeKind;
  ScopeID: number | null;
  PermissionID: number;
  PermissionPublicID: string;
  PermissionName: string;
  Description: string;
  Resource: string;
  Action: string;
}

export interface RBACAuditEntry {
  ID: number;
  OccurredAt: string;
  ActorKind: "user" | "api_key" | "system";
  ActorID?: number | null;
  Action: string;
  TargetKind: string;
  TargetID: number;
  Before?: unknown | null;
  After?: unknown | null;
  Reason?: string | null;
  IPAddress?: string | null;
  RequestID?: string | null;
}

export interface RBACAuditPage {
  data: RBACAuditEntry[];
  page: number;
  page_size: number;
  total: number;
}

export interface RBACPermissionRoleGrant {
  role_id: number;
  role_name: RoleName;
  scope_kind: ScopeKind;
}

export interface RBACPermissionInheritedRoleGrant
  extends RBACPermissionRoleGrant {
  via: RBACRoleHierarchyRef[];
}

export interface RBACSnapshot {
  user_id: number;
  is_api_key: boolean;
  assignments: RBACAssignment[];
  permissions: Record<string, Record<string, boolean>>;
  loaded_at: string;
  version: number;
}

interface APIList<T> {
  data: T[];
}
interface APIResource<T> {
  data: T;
}

// ── API methods ─────────────────────────────────────────────────────

export const rbacService = {
  // Roles
  listRoles: (params?: {
    scope_kind?: ScopeKind;
    organization_id?: number;
    name?: string;
  }): Promise<RBACRole[]> => {
    const q = new URLSearchParams();
    if (params?.scope_kind) q.set("scope_kind", params.scope_kind);
    if (params?.organization_id !== undefined)
      q.set("organization_id", String(params.organization_id));
    if (params?.name) q.set("name", params.name);
    const qs = q.toString();
    return fetchJsonWithAuth<APIList<RBACRole>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles${qs ? `?${qs}` : ""}`,
    ).then((r) => r.data ?? []);
  },

  getRole: (id: number): Promise<RBACRoleDetail> =>
    fetchJsonWithAuth<APIResource<RBACRoleDetail>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles/${id}`,
    ).then((r) => r.data),

  listRoleDetails: (params?: {
    scope_kind?: ScopeKind;
    organization_id?: number;
  }): Promise<RBACRoleDetail[]> => {
    const q = new URLSearchParams();
    q.set("detail", "true");
    if (params?.scope_kind) q.set("scope_kind", params.scope_kind);
    if (params?.organization_id !== undefined)
      q.set("organization_id", String(params.organization_id));
    return fetchJsonWithAuth<APIList<RBACRoleDetail>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles?${q.toString()}`,
    ).then((r) => r.data ?? []);
  },

  createRole: (body: {
    name: string;
    display_name: string;
    description?: string;
    scope_kind: ScopeKind;
    organization_id?: number;
    permission_ids?: number[];
  }): Promise<RBACRole> =>
    fetchJsonWithAuth<APIResource<RBACRole>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles`,
      { method: "POST", body: JSON.stringify(body) },
    ).then((r) => r.data),

  updateRole: (
    id: number,
    body: {
      display_name: string;
      description?: string | null;
      permission_ids?: number[];
    },
  ): Promise<{ id: number }> =>
    fetchJsonWithAuth<APIResource<{ id: number }>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles/${id}`,
      { method: "PUT", body: JSON.stringify(body) },
    ).then((r) => r.data),

  deleteRole: (id: number): Promise<void> =>
    fetchJsonWithAuth<void>(`${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles/${id}`, {
      method: "DELETE",
    }),

  addRoleInheritance: (
    id: number,
    inherits_from_role_id: number,
  ): Promise<{ id: number; role_id: number; inherits_from_role_id: number }> =>
    fetchJsonWithAuth<
      APIResource<{ id: number; role_id: number; inherits_from_role_id: number }>
    >(`${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles/${id}/inherits`, {
      method: "POST",
      body: JSON.stringify({ inherits_from_role_id }),
    }).then((r) => r.data),

  deleteRoleInheritance: (
    id: number,
    inherits_from_role_id: number,
  ): Promise<void> =>
    fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles/${id}/inherits/${inherits_from_role_id}`,
      { method: "DELETE" },
    ),

  // Permissions
  listPermissions: (): Promise<RBACPermission[]> =>
    fetchJsonWithAuth<APIList<RBACPermission>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/permissions`,
    ).then((r) => r.data ?? []),

  listPermissionRoles: (
    id: number,
  ): Promise<{
    direct: RBACPermissionRoleGrant[];
    inherited: RBACPermissionInheritedRoleGrant[];
  }> =>
    fetchJsonWithAuth<
      APIResource<{
        direct?: RBACPermissionRoleGrant[];
        inherited?: RBACPermissionInheritedRoleGrant[];
      }>
    >(`${TOKAMAK_API_BASE_URL}v1/admin/rbac/permissions/${id}/roles`).then(
      (r) => ({
        direct: r.data?.direct ?? [],
        inherited: r.data?.inherited ?? [],
      }),
    ),

  // Audit
  listAudit: (params?: {
    actor?: string;
    action?: string;
    from?: string;
    to?: string;
    page?: number;
  }): Promise<RBACAuditPage> => {
    const q = new URLSearchParams();
    if (params?.actor) q.set("actor", params.actor);
    if (params?.action) q.set("action", params.action);
    if (params?.from) q.set("from", params.from);
    if (params?.to) q.set("to", params.to);
    if (params?.page) q.set("page", String(params.page));
    const qs = q.toString();
    return fetchJsonWithAuth<RBACAuditPage>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/audit${qs ? `?${qs}` : ""}`,
    );
  },

  // Assignments
  listAssignmentsByScope: (
    scope_kind: ScopeKind,
    scope_id?: number | null,
  ): Promise<RBACAssignment[]> => {
    const q = new URLSearchParams({ scope_kind });
    if (scope_id != null) q.set("scope_id", String(scope_id));
    return fetchJsonWithAuth<APIList<RBACAssignment>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/assignments?${q.toString()}`,
    ).then((r) => r.data ?? []);
  },

  assign: (body: {
    principal_kind: PrincipalKind;
    principal_id: number;
    role_id: number;
    scope_kind: ScopeKind;
    scope_id?: number | null;
    expires_at?: string | null;
    reason?: string;
  }): Promise<RBACAssignment> =>
    fetchJsonWithAuth<APIResource<RBACAssignment>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/assignments`,
      { method: "POST", body: JSON.stringify(body) },
    ).then((r) => r.data),

  revoke: (
    id: number,
    params?: { principal_kind?: PrincipalKind; principal_id?: number },
  ): Promise<void> => {
    const q = new URLSearchParams();
    if (params?.principal_kind) q.set("principal_kind", params.principal_kind);
    if (params?.principal_id !== undefined)
      q.set("principal_id", String(params.principal_id));
    const qs = q.toString();
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/assignments/${id}${qs ? `?${qs}` : ""}`,
      { method: "DELETE" },
    );
  },

  // Scope Role Grants — attach a role to an entity (platform/org) so
  // every member of that entity dynamically inherits the role's
  // permissions.
  listScopeRoleGrants: (
    scope_kind: ScopeKind,
    scope_id?: number | null,
  ): Promise<RBACScopeRoleGrant[]> => {
    const q = new URLSearchParams({ scope_kind });
    if (scope_id != null) q.set("scope_id", String(scope_id));
    return fetchJsonWithAuth<APIList<RBACScopeRoleGrant>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/scope-role-grants?${q.toString()}`,
    ).then((r) => r.data ?? []);
  },

  attachScopeRole: (body: {
    scope_kind: ScopeKind;
    scope_id?: number | null;
    role_id: number;
    expires_at?: string | null;
    reason?: string;
  }): Promise<RBACScopeRoleGrant> =>
    fetchJsonWithAuth<APIResource<RBACScopeRoleGrant>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/scope-role-grants`,
      { method: "POST", body: JSON.stringify(body) },
    ).then((r) => r.data),

  // The detach endpoint authorizes against the scope the grant is attached
  // at, so the caller must name the scope it listed the grant from — org
  // admins detaching without it are refused (platform admins may omit it).
  detachScopeRole: (
    grantId: number,
    scopeKind: ScopeKind,
    scopeId?: number,
  ): Promise<void> => {
    const params = new URLSearchParams({ scope_kind: scopeKind });
    if (scopeId != null) params.set("scope_id", String(scopeId));
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/scope-role-grants/${grantId}?${params.toString()}`,
      { method: "DELETE" },
    );
  },

  listPrincipalAssignments: (
    kind: PrincipalKind,
    id: number,
  ): Promise<RBACAssignment[]> =>
    fetchJsonWithAuth<APIList<RBACAssignment>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/principals/${kind}/${id}/assignments`,
    ).then((r) => r.data ?? []),

  listPrincipalEffectivePermissions: (
    kind: PrincipalKind,
    id: number,
  ): Promise<RBACEffectivePermission[]> =>
    fetchJsonWithAuth<APIList<RBACEffectivePermission>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/principals/${kind}/${id}/effective-permissions`,
    ).then((r) => r.data ?? []),

  // Caller-self introspection
  myPermissions: (): Promise<RBACSnapshot> =>
    fetchJsonWithAuth<APIResource<RBACSnapshot>>(
      `${TOKAMAK_API_BASE_URL}v1/me/permissions`,
    ).then((r) => r.data),
};

// ── helpers for UI gates ────────────────────────────────────────────

/**
 * snapshotCan reports whether the snapshot grants the permission at the
 * given (scopeKind, scopeId) tuple. Mirrors snapshot.go's Can() exactly
 * — the bucket key is "scopeKind:" for platform, "scopeKind:id" for
 * everything else.
 */
export function snapshotCan(
  snap: RBACSnapshot | null | undefined,
  scopeKind: ScopeKind,
  scopeId: number | null,
  permission: string,
): boolean {
  if (!snap) return false;
  const key = scopeId == null ? `${scopeKind}:` : `${scopeKind}:${scopeId}`;
  const bucket = snap.permissions?.[key];
  return Boolean(bucket?.[permission]);
}
