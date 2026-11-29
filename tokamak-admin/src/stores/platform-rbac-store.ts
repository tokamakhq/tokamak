import { create } from "zustand";
import { rbacService, type RBACSnapshot } from "@/services/rbac-service";

export type PlatformRole = "admin" | "manager" | "member";

export const PlatformPermissions = {
  OrgOutcomesReport: "org.outcomes.report",
  OrgOutcomesVerify: "org.outcomes.verify",
  OrgAdmin: "org.admin",
  OrgMembersView: "org.members.view",
  OrgMembersInvite: "org.members.invite",
  OrgView: "platform.organization.view",
  MembersInvite: "platform.members.invite",
  MembersView: "platform.members.view",
  MembersManageRoles: "platform.members.manage_roles",
  AdminUsers: "admin.users.manage",
  AdminInvites: "admin.invites.manage",
  AdminWorkspace: "admin.workspace.manage",
  AdminModels: "admin.models.manage",
  AdminSettings: "admin.settings.manage",
  AdminFlags: "admin.feature_flags.manage",
  // Org-scoped management permissions. An organization's own
  // admins hold these for their org; the admin surfaces accept either the
  // platform admin.* permission or the matching org.* permission.
  OrgModels: "org.models.manage",
  // Bring your own key: the org's provider keys, mappings and routing
  // (owner and admin).
  OrgProviders: "org.providers.manage",
  // Agents on service accounts; kept in step with tokamak-web.
  OrgAgentsManage: "org.agents.manage",
  // Usage-limit delegation.
  OrgUsageLimits: "org.usage_limits.manage",
} as const;

export type PlatformPermissionName =
  (typeof PlatformPermissions)[keyof typeof PlatformPermissions];

interface PlatformRbacState {
  role: PlatformRole | null;
  permissions: Set<string>;
  isLoading: boolean;
  lastCheckedAt: number | null;
  lastError: string | null;
  loadPlatformAccess: (force?: boolean) => Promise<void>;
  hasPermission: (name: string) => boolean;
  reset: () => void;
}

const CACHE_TTL_MS = 60_000;
let accessGeneration = 0;
let pendingAccess: Promise<void> | null = null;

// Role names the RBAC engine assigns at platform/org scope, ranked so the
// strongest one the caller holds wins. "owner" collapses onto "admin": the
// admin surfaces only distinguish admin / manager / member.
const ROLE_RANK: Record<string, number> = {
  owner: 3,
  admin: 3,
  manager: 2,
  member: 1,
};

function roleFromSnapshot(snapshot: RBACSnapshot): PlatformRole | null {
  let best: PlatformRole | null = null;
  let bestRank = 0;
  for (const assignment of snapshot.assignments ?? []) {
    if (assignment.ScopeKind !== "platform" && assignment.ScopeKind !== "org") {
      continue;
    }
    const name = String(assignment.RoleName ?? "").toLowerCase();
    const rank = ROLE_RANK[name] ?? 0;
    if (rank <= bestRank) continue;
    bestRank = rank;
    best = name === "manager" ? "manager" : rank === 1 ? "member" : "admin";
  }
  return best;
}

// Flatten every granted permission across all scope buckets into one set.
// The admin section nav gates on permission names only (never on the scope
// they were granted at), and the backend re-authorizes each call per scope.
function permissionsFromSnapshot(snapshot: RBACSnapshot): Set<string> {
  const out = new Set<string>();
  for (const bucket of Object.values(snapshot.permissions ?? {})) {
    for (const [name, granted] of Object.entries(bucket ?? {})) {
      if (granted) out.add(name);
    }
  }
  return out;
}

export const usePlatformRbacStore = create<PlatformRbacState>((set, get) => ({
  role: null,
  permissions: new Set<string>(),
  isLoading: false,
  lastCheckedAt: null,
  lastError: null,
  async loadPlatformAccess(force = false) {
    if (pendingAccess) return pendingAccess;
    const { lastCheckedAt } = get();
    if (!force && lastCheckedAt && Date.now() - lastCheckedAt < CACHE_TTL_MS)
      return;
    const generation = accessGeneration;
    set({ isLoading: true, lastError: null });
    const request = (async () => {
      try {
        const snapshot = await rbacService.myPermissions();
        if (generation !== accessGeneration) return;
        set({
          role: roleFromSnapshot(snapshot),
          permissions: permissionsFromSnapshot(snapshot),
          isLoading: false,
          lastCheckedAt: Date.now(),
        });
      } catch (err) {
        if (generation !== accessGeneration) return;
        set({
          role: null,
          permissions: new Set<string>(),
          isLoading: false,
          lastCheckedAt: Date.now(),
          lastError: err instanceof Error ? err.message : String(err),
        });
      }
    })();
    pendingAccess = request;
    try {
      await request;
    } finally {
      if (pendingAccess === request) pendingAccess = null;
    }
  },
  hasPermission(name: string) {
    return get().permissions.has(name);
  },
  reset() {
    accessGeneration += 1;
    pendingAccess = null;
    set({
      role: null,
      permissions: new Set<string>(),
      isLoading: false,
      lastCheckedAt: null,
      lastError: null,
    });
  },
}));

export function usePlatformRole(): PlatformRole | null {
  return usePlatformRbacStore((s) => s.role);
}

export function usePlatformPermission(name: string): boolean {
  return usePlatformRbacStore((s) => s.permissions.has(name));
}

export function useIsPlatformAdmin(): boolean {
  return usePlatformRbacStore((s) => s.role === "admin");
}

export function useIsPlatformManagerOrAdmin(): boolean {
  return usePlatformRbacStore(
    (s) => s.role === "admin" || s.role === "manager",
  );
}

export type SettingsAccess = "loading" | "error" | "denied" | "allowed";

// A failed or still-pending permission load is not a refusal: only a loaded
// set that lacks the permission says "permission is required".
export function settingsAccess(state: {
  permissions: Set<string>;
  lastCheckedAt: number | null;
  lastError: string | null;
}): SettingsAccess {
  if (state.lastError) return "error";
  if (state.lastCheckedAt === null) return "loading";
  return state.permissions.has(PlatformPermissions.AdminSettings) ? "allowed" : "denied";
}

// The Models area needs admin.models.manage, as the gateway does for
// /v1/admin/models/manage. Same states as settingsAccess.
export function modelsAccess(state: {
  permissions: Set<string>;
  lastCheckedAt: number | null;
  lastError: string | null;
}): SettingsAccess {
  if (state.lastError) return "error";
  if (state.lastCheckedAt === null) return "loading";
  return state.permissions.has(PlatformPermissions.AdminModels) ? "allowed" : "denied";
}
