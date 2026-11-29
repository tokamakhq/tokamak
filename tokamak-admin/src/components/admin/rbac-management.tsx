import { lazy, Suspense, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  Check,
  ChevronDown,
  CheckCircle2,
  Copy,
  Download,
  GitBranch,
  Info,
  List,
  Network,
  Loader2,
  Lock,
  MoreHorizontal,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  Shield,
  Trash2,
  UserRound,
} from "lucide-react";

import { Badge } from "@tokamak/ui";
import { Button, Checkbox } from "@tokamak/ui";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@tokamak/ui";
import {
  Command,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
} from "@tokamak/ui";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@tokamak/ui";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@tokamak/ui";
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import { Label } from "@tokamak/ui";
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@tokamak/ui";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@tokamak/ui";
import { Textarea } from "@tokamak/ui";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@tokamak/ui";

import {
  rbacService,
  type RBACAuditEntry,
  type RBACAssignment,
  type RBACEffectivePermission,
  type RBACPermissionInheritedRoleGrant,
  type RBACPermission,
  type RBACPermissionRoleGrant,
  type RBACRole,
  type RBACRoleDetail,
  type RBACSnapshot,
  type ScopeKind,
} from "@/services/rbac-service";
import { apiKeyService, userManagementService } from "@/services/admin-service";
// trustPlaneService imports retired with the override scope pickers.
import { useAuth } from "@/stores/auth-store";
import { cn } from "@/lib/utils";
import {
  SCOPE_LABEL,
  buildRoleTree,
  cloneRoleMachineName,
  descendantRoleIDs,
  findRoleNameCollision,
  groupBy,
  roleCollisionMessage,
  rolePermissionChips,
  rolePermissionCounts,
  viaLabel,
  type RoleTreeNodeData,
} from "./rbac-helpers";
import {
  EmptyState,
  ErrorBanner,
  Field,
  LoadingBlock,
  ScopeBadge,
  StatsRow,
  Toolbar,
} from "./rbac-shared";
import { RBAC_COPY, RBAC_LOCAL_STORAGE_KEYS } from "./rbac-copy";
import { ScopeRoleGrantsPanel } from "./scope-role-grants-panel";
import {
  isOverrideScope,
  overrideScopes,
  primaryScopes,
} from "./rbac-scope-tree";
import { ScopeSelect } from "./scope-select";
import { CreateRoleWizard } from "./create-role-wizard";
import {
  ROLE_MODEL_FROZEN,
  ROLE_MODEL_FROZEN_NOTICE,
} from "./role-model-frozen";

// Lazy-loaded so the reactflow + elkjs bundle is fetched only when the user
// opens Diagram view. List/Tree modes (default) are unaffected.
const RBACDiagram = lazy(() => import("./rbac-diagram"));

function PermissionsScopeSections({
  groupedByScopeResource,
  renderScopeCard,
}: {
  groupedByScopeResource: Map<ScopeKind, Map<string, RBACPermission[]>>;
  renderScopeCard: (s: ScopeKind) => React.ReactNode;
}) {
  const visiblePrimary = primaryScopes()
    .map((n) => n.kind)
    .filter((k) => groupedByScopeResource.has(k));
  const visibleOverrides = overrideScopes()
    .map((n) => n.kind)
    .filter((k) => groupedByScopeResource.has(k));

  return (
    <div className="space-y-6">
      {visiblePrimary.length > 0 && (
        <div className="space-y-5">
          <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
            {RBAC_COPY.permissionsTab.primaryHeading}
          </h3>
          {visiblePrimary.map((s) => renderScopeCard(s))}
        </div>
      )}
      {visibleOverrides.length > 0 && (
        <div className="space-y-5">
          <div className="flex items-center gap-3 pt-2">
            <div className="h-px flex-1 bg-border" />
            <span className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-muted-foreground">
              {RBAC_COPY.permissionsTab.overrideDivider}
              <Tooltip>
                <TooltipTrigger asChild>
                  <span
                    className="inline-flex cursor-help text-muted-foreground/70"
                    aria-label="About per-entity overrides"
                  >
                    <Info className="size-3.5" />
                  </span>
                </TooltipTrigger>
                <TooltipContent className="max-w-xs">
                  {RBAC_COPY.permissionsTab.overrideDividerHelper}
                </TooltipContent>
              </Tooltip>
            </span>
            <div className="h-px flex-1 bg-border" />
          </div>
          {visibleOverrides.map((s) => renderScopeCard(s))}
        </div>
      )}
    </div>
  );
}

const PRINCIPAL_CACHE_TTL_MS = 60_000;

const AUDIT_ACTIONS = [
  "assignment.grant",
  "assignment.update",
  "assignment.revoke",
  "assignment.expiry_skip",
  "role.create",
  "role.update",
  "role.delete",
  "role.grant_permission",
  "role.update_permission",
  "role.revoke_permission",
  "hierarchy.add",
  "hierarchy.update",
  "hierarchy.remove",
];

type RBACManagementTab =
  | "roles"
  | "permissions"
  | "assignments"
  | "audit"
  | "people";

type PrincipalUserInfo = {
  displayName: string;
  email?: string;
  fetchedAt: number;
};

export function RBACManagement() {
  const [activeTab, setActiveTab] = useState<RBACManagementTab>("roles");
  const [focusedRoleID, setFocusedRoleID] = useState<number | null>(null);

  const openFocusedRole = (roleID: number) => {
    setFocusedRoleID(roleID);
    setActiveTab("roles");
  };

  return (
    <div className="space-y-6">
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            Access Control
          </h1>
          <p className="mt-1 max-w-2xl text-sm text-muted-foreground">
            Centralized roles, permissions, and assignments. System roles are
            seeded and read-only;{" "}
            {ROLE_MODEL_FROZEN
              ? "existing roles are assigned to principals per organization and scope."
              : "custom roles can be authored per organization for any scope."}
          </p>
        </div>
      </header>

      <MyAccessBanner />

      <Tabs
        value={activeTab}
        onValueChange={(value) => setActiveTab(value as RBACManagementTab)}
      >
        <TabsList>
          <TabsTrigger value="roles">Roles</TabsTrigger>
          <TabsTrigger value="permissions">Permissions</TabsTrigger>
          <TabsTrigger value="assignments">Assignments</TabsTrigger>
          <TabsTrigger value="audit">Audit</TabsTrigger>
          <TabsTrigger value="people">People</TabsTrigger>
        </TabsList>

        <TabsContent value="roles">
          <RolesTab focusedRoleID={focusedRoleID} />
        </TabsContent>
        <TabsContent value="permissions">
          <PermissionsTab onOpenRole={openFocusedRole} />
        </TabsContent>
        <TabsContent value="assignments">
          <AssignmentsTab />
        </TabsContent>
        <TabsContent value="audit">
          <AuditTab />
        </TabsContent>
        <TabsContent value="people">
          <PeopleTab />
        </TabsContent>
      </Tabs>
    </div>
  );
}

// My access banner

function MyAccessBanner() {
  const [snapshot, setSnapshot] = useState<RBACSnapshot | null>(null);
  const [loading, setLoading] = useState(true);
  const [expanded, setExpanded] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let alive = true;
    rbacService
      .myPermissions()
      .then((data) => {
        if (alive) setSnapshot(data);
      })
      .catch((e) => {
        if (alive) {
          setError(
            e instanceof Error ? e.message : "Failed to load your access",
          );
        }
      })
      .finally(() => {
        if (alive) setLoading(false);
      });
    return () => {
      alive = false;
    };
  }, []);

  const assignments = snapshot?.assignments ?? [];
  const grouped = useMemo(
    () => groupBy(assignments, assignmentScopeKey),
    [assignments],
  );
  const scopeCount = grouped.size;

  return (
    <Card className="gap-3 py-4">
      <Collapsible open={expanded} onOpenChange={setExpanded}>
        <CardHeader className="px-4 [.border-b]:pb-3">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div>
              <CardTitle className="flex items-center gap-2 text-sm">
                <Shield className="size-4" />
                My access
              </CardTitle>
              <CardDescription>
                {loading
                  ? "Loading your RBAC snapshot..."
                  : error
                    ? "Your access summary could not be loaded."
                    : `You hold ${assignments.length} assignment${
                        assignments.length === 1 ? "" : "s"
                      } across ${scopeCount} scope${scopeCount === 1 ? "" : "s"}`}
              </CardDescription>
            </div>
            {!loading && !error && (
              <CollapsibleTrigger asChild>
                <Button variant="ghost" size="sm" className="h-8">
                  Details
                  <ChevronDown
                    className={cn(
                      "ml-1.5 size-3.5 transition-transform",
                      expanded && "rotate-180",
                    )}
                  />
                </Button>
              </CollapsibleTrigger>
            )}
          </div>
        </CardHeader>
        {error && (
          <CardContent className="px-4">
            <ErrorBanner message={error} />
          </CardContent>
        )}
        {!loading && !error && (
          <CollapsibleContent>
            <CardContent className="px-4">
              {assignments.length === 0 ? (
                <EmptyState
                  compact
                  icon={CheckCircle2}
                  title="No direct assignments"
                  message="Your current RBAC snapshot has no direct role assignments."
                />
              ) : (
                <div className="grid gap-3 md:grid-cols-2">
                  {[...grouped.entries()].map(([scopeKey, list]) => (
                    <div key={scopeKey} className="rounded-lg border p-3">
                      <div className="mb-2 flex items-center gap-2">
                        <ScopeBadge scope={list[0].ScopeKind} />
                        <span className="text-sm font-medium">
                          {assignmentScopeLabel(list[0])}
                        </span>
                      </div>
                      <div className="flex flex-wrap gap-1.5">
                        {list.map((assignment) => (
                          <Badge key={assignment.ID} variant="secondary">
                            {assignment.RoleName}
                          </Badge>
                        ))}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </CardContent>
          </CollapsibleContent>
        )}
      </Collapsible>
    </Card>
  );
}

// Roles tab

type RolesViewMode = "list" | "tree" | "diagram";

function readRolesViewMode(): RolesViewMode {
  if (typeof window === "undefined") return "diagram";
  const raw = window.localStorage.getItem(
    RBAC_LOCAL_STORAGE_KEYS.rolesViewMode,
  );
  if (raw === "list" || raw === "tree" || raw === "diagram") return raw;
  return "diagram";
}

function readShowAllScopes(): boolean {
  if (typeof window === "undefined") return false;
  return (
    window.localStorage.getItem(RBAC_LOCAL_STORAGE_KEYS.showAllScopes) === "1"
  );
}

function readHowRbacDismissed(): boolean {
  if (typeof window === "undefined") return false;
  return (
    window.localStorage.getItem(RBAC_LOCAL_STORAGE_KEYS.howRbacWorksDismissed) ===
    "1"
  );
}

function HowRbacWorksPanel() {
  const [dismissed, setDismissed] = useState<boolean>(readHowRbacDismissed);
  if (dismissed) return null;
  const dismiss = () => {
    setDismissed(true);
    if (typeof window !== "undefined") {
      window.localStorage.setItem(
        RBAC_LOCAL_STORAGE_KEYS.howRbacWorksDismissed,
        "1",
      );
    }
  };
  return (
    <div className="flex items-start gap-3 rounded-md border border-primary/30 bg-primary/[0.03] p-3">
      <Info className="mt-0.5 size-4 shrink-0 text-primary" />
      <div className="flex-1 space-y-1">
        <p className="text-sm font-medium">
          {RBAC_COPY.rolesTab.helpPanelTitle}
        </p>
        <p className="text-xs leading-relaxed text-muted-foreground">
          {ROLE_MODEL_FROZEN
            ? RBAC_COPY.rolesTab.helpPanelBodyFrozen
            : RBAC_COPY.rolesTab.helpPanelBody}
        </p>
      </div>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        className="h-7 shrink-0 px-2 text-xs"
        onClick={dismiss}
      >
        {RBAC_COPY.rolesTab.helpPanelDismiss}
      </Button>
    </div>
  );
}

function RolesTab({ focusedRoleID }: { focusedRoleID: number | null }) {
  const callerOrganizationID = useAuth((state) => state.user?.organization_id);
  const [roles, setRoles] = useState<RBACRole[]>([]);
  const [permissions, setPermissions] = useState<RBACPermission[]>([]);
  const [roleDetails, setRoleDetails] = useState<Map<number, RBACRoleDetail>>(
    () => new Map(),
  );
  const [resolvedOrganizationID, setResolvedOrganizationID] = useState<
    number | null
  >(callerOrganizationID ?? null);
  const [scope, setScope] = useState<ScopeKind | "all">("all");
  const [viewMode, setViewModeState] = useState<RolesViewMode>(readRolesViewMode);
  const setViewMode = (mode: RolesViewMode) => {
    setViewModeState(mode);
    if (typeof window !== "undefined") {
      window.localStorage.setItem(
        RBAC_LOCAL_STORAGE_KEYS.rolesViewMode,
        mode,
      );
    }
  };
  const [showAllScopes, setShowAllScopesState] = useState<boolean>(
    readShowAllScopes,
  );
  const setShowAllScopes = (next: boolean) => {
    setShowAllScopesState(next);
    if (typeof window !== "undefined") {
      window.localStorage.setItem(
        RBAC_LOCAL_STORAGE_KEYS.showAllScopes,
        next ? "1" : "0",
      );
    }
  };
  const [overridesExpanded, setOverridesExpanded] = useState<boolean>(false);
  const [query, setQuery] = useState("");
  const [loading, setLoading] = useState(false);
  const [editing, setEditing] = useState<RBACRole | null>(null);
  const [cloning, setCloning] = useState<RBACRole | null>(null);
  const [creating, setCreating] = useState(false);
  const [creatingDefaultScope, setCreatingDefaultScope] =
    useState<ScopeKind | null>(null);
  const [wizardOpen, setWizardOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const reload = async (signal?: AbortSignal) => {
    setLoading(true);
    setError(null);
    try {
      const [details, permissionList] = await Promise.all([
        rbacService.listRoleDetails(
          resolvedOrganizationID != null
            ? { organization_id: resolvedOrganizationID }
            : undefined,
        ),
        rbacService.listPermissions(),
      ]);
      if (signal?.aborted) return;
      setRoles(details);
      setPermissions(permissionList);
      setRoleDetails(new Map(details.map((d) => [d.ID, d])));
    } catch (e) {
      if (signal?.aborted) return;
      setError(e instanceof Error ? e.message : "Failed to load roles");
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  };

  useEffect(() => {
    const ac = new AbortController();
    void reload(ac.signal);
    return () => ac.abort();
  }, [resolvedOrganizationID]);

  useEffect(() => {
    if (callerOrganizationID != null) {
      setResolvedOrganizationID(callerOrganizationID);
      return;
    }
    let alive = true;
    rbacService
      .myPermissions()
      .then((snapshot) => {
        if (alive) {
          setResolvedOrganizationID(organizationIDFromSnapshot(snapshot));
        }
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, [callerOrganizationID]);

  useEffect(() => {
    if (!focusedRoleID || roles.length === 0) return;
    const role = roles.find((r) => r.ID === focusedRoleID);
    if (!role) return;

    setScope(role.ScopeKind);
    setQuery("");
    if (isOverrideScope(role.ScopeKind)) {
      setOverridesExpanded(true);
    }
    const timeout = window.setTimeout(() => {
      document
        .getElementById(`rbac-role-${focusedRoleID}`)
        ?.scrollIntoView({ block: "center", behavior: "smooth" });
    }, 0);
    return () => window.clearTimeout(timeout);
  }, [focusedRoleID, roles]);

  const visible = useMemo(() => {
    const q = query.trim().toLowerCase();
    return roles.filter((r) => {
      if (scope !== "all" && r.ScopeKind !== scope) return false;
      if (!q) return true;
      return (
        r.Name.toLowerCase().includes(q) ||
        r.DisplayName.toLowerCase().includes(q) ||
        (r.Description ?? "").toLowerCase().includes(q)
      );
    });
  }, [roles, scope, query]);

  const grouped = useMemo(() => groupBy(visible, (r) => r.ScopeKind), [visible]);

  const overrideCustomCount = useMemo(
    () =>
      roles.filter((r) => isOverrideScope(r.ScopeKind) && !r.IsSystem).length,
    [roles],
  );

  const primaryKinds = useMemo(
    () => primaryScopes().map((n) => n.kind),
    [],
  );
  const overrideKinds = useMemo(
    () => overrideScopes().map((n) => n.kind),
    [],
  );
  const visiblePrimary = useMemo(
    () => primaryKinds.filter((k) => grouped.has(k)),
    [grouped, primaryKinds],
  );
  const visibleOverrides = useMemo(
    () => overrideKinds.filter((k) => grouped.has(k)),
    [grouped, overrideKinds],
  );
  const overridesOpen = showAllScopes || overridesExpanded;

  const stats = useMemo(() => {
    const system = roles.filter((r) => r.IsSystem).length;
    const scopes = new Set(roles.map((r) => r.ScopeKind)).size;
    return { total: roles.length, system, custom: roles.length - system, scopes };
  }, [roles]);

  return (
    <section className="space-y-4">
      <div className="space-y-2">
        <p className="text-sm text-muted-foreground">
          {RBAC_COPY.rolesTab.subtitle}
        </p>
        <HowRbacWorksPanel />
      </div>

      <StatsRow
        items={[
          { label: "Total roles", value: stats.total },
          { label: "System", value: stats.system },
          { label: "Custom", value: stats.custom },
          { label: "Scopes covered", value: stats.scopes },
        ]}
      />

      <Toolbar
        query={query}
        onQuery={setQuery}
        scope={scope}
        onScope={setScope}
        onRefresh={reload}
        action={
          <div className="flex flex-wrap items-center gap-2">
            <div
              className="inline-flex rounded-md border bg-background p-0.5"
              role="group"
              aria-label="Roles view mode"
            >
              <Button
                type="button"
                variant={viewMode === "list" ? "secondary" : "ghost"}
                size="sm"
                className="h-7 px-2"
                onClick={() => setViewMode("list")}
                aria-pressed={viewMode === "list"}
                title={RBAC_COPY.rolesTab.viewModeList}
              >
                <List className="size-3.5" />
              </Button>
              <Button
                type="button"
                variant={viewMode === "tree" ? "secondary" : "ghost"}
                size="sm"
                className="h-7 px-2"
                onClick={() => setViewMode("tree")}
                aria-pressed={viewMode === "tree"}
                title={RBAC_COPY.rolesTab.viewModeTree}
              >
                <GitBranch className="size-3.5" />
              </Button>
              <Button
                type="button"
                variant={viewMode === "diagram" ? "secondary" : "ghost"}
                size="sm"
                className="h-7 px-2"
                onClick={() => setViewMode("diagram")}
                aria-pressed={viewMode === "diagram"}
                title={RBAC_COPY.rolesTab.viewModeDiagram}
              >
                <Network className="size-3.5" />
              </Button>
            </div>
            <Button
              type="button"
              variant={showAllScopes ? "secondary" : "outline"}
              size="sm"
              className="h-8"
              onClick={() => setShowAllScopes(!showAllScopes)}
              aria-pressed={showAllScopes}
            >
              {showAllScopes
                ? RBAC_COPY.rolesTab.showAllToggleHide
                : RBAC_COPY.rolesTab.showAllToggle}
            </Button>
            <div className="inline-flex" hidden={ROLE_MODEL_FROZEN}>
              <Button
                size="sm"
                className="rounded-r-none"
                disabled={ROLE_MODEL_FROZEN}
                title={ROLE_MODEL_FROZEN ? ROLE_MODEL_FROZEN_NOTICE : undefined}
                onClick={() => setWizardOpen(true)}
              >
                <Plus className="mr-1.5 size-4" />{" "}
                {RBAC_COPY.rolesTab.newRoleWizard}
              </Button>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button
                    size="sm"
                    variant="default"
                    className="rounded-l-none border-l border-primary-foreground/20 px-1.5"
                    aria-label="More create options"
                  >
                    <ChevronDown className="size-3.5" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem
                    disabled={ROLE_MODEL_FROZEN}
                    onSelect={(e) => {
                      e.preventDefault();
                      if (ROLE_MODEL_FROZEN) return;
                      setCreating(true);
                    }}
                  >
                    {RBAC_COPY.rolesTab.newRoleQuick}
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </div>
        }
      />

      {error && <ErrorBanner message={error} />}

      {loading ? (
        <LoadingBlock />
      ) : viewMode === "diagram" ? (
        <Suspense
          fallback={
            <div className="flex h-[640px] items-center justify-center rounded-lg border bg-muted/10 text-sm text-muted-foreground">
              <Loader2 className="mr-2 size-4 animate-spin" />
              {RBAC_COPY.diagram.loading}
            </div>
          }
        >
          <RBACDiagram
            roles={roles}
            roleDetails={roleDetails}
            permissions={permissions}
            onOpenRole={(role) => setEditing(role)}
            onCreateRoleAtScope={
              ROLE_MODEL_FROZEN
                ? undefined
                : (s) => {
                    setCreatingDefaultScope(s);
                    setCreating(true);
                  }
            }
          />
        </Suspense>
      ) : visible.length === 0 ? (
        <EmptyState
          icon={Shield}
          title={roles.length === 0 ? "No roles available" : "No roles match"}
          message={
            roles.length === 0
              ? ROLE_MODEL_FROZEN
                ? "Seeded roles are not visible yet. Refresh after migrations finish."
                : "Seeded roles are not visible yet. Refresh after migrations finish, or create the first custom role."
              : "No role matches the current search and scope filter."
          }
          action={
            roles.length === 0 && !ROLE_MODEL_FROZEN ? (
              <Button size="sm" onClick={() => setWizardOpen(true)}>
                <Plus className="mr-1.5 size-4" />{" "}
                {RBAC_COPY.rolesTab.newRole}
              </Button>
            ) : (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setQuery("");
                  setScope("all");
                }}
              >
                Clear filters
              </Button>
            )
          }
        />
      ) : (
        <div className="space-y-6">
          {visiblePrimary.length > 0 && (
            <div className="space-y-5">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                {RBAC_COPY.rolesTab.primarySectionLabel}
              </h3>
              {visiblePrimary.map((s) => (
                <RoleScopeGroup
                  key={s}
                  scope={s}
                  roles={grouped.get(s) ?? []}
                  permissions={permissions}
                  roleDetails={roleDetails}
                  focusedRoleID={focusedRoleID}
                  viewMode={viewMode}
                  onEdit={setEditing}
                  onClone={setCloning}
                  onDelete={async (r) => {
                    if (
                      !window.confirm(
                        `Delete role "${r.DisplayName}" (${r.Name})? This cannot be undone.`,
                      )
                    )
                      return;
                    try {
                      await rbacService.deleteRole(r.ID);
                      await reload();
                    } catch (e) {
                      setError(
                        e instanceof Error ? e.message : "Failed to delete",
                      );
                    }
                  }}
                />
              ))}
            </div>
          )}
          {visibleOverrides.length > 0 && (
            <Collapsible
              open={overridesOpen}
              onOpenChange={(next) => {
                setOverridesExpanded(next);
                if (!next && showAllScopes) {
                  setShowAllScopes(false);
                }
              }}
            >
              <CollapsibleTrigger
                className="flex w-full items-center gap-2 rounded-md border border-dashed bg-muted/20 px-3 py-2 text-left text-xs font-semibold uppercase tracking-wider text-muted-foreground transition hover:bg-muted/40"
                aria-expanded={overridesOpen}
              >
                <ChevronDown
                  className={cn(
                    "size-3.5 shrink-0 transition-transform",
                    overridesOpen ? "rotate-0" : "-rotate-90",
                  )}
                />
                <span className="flex-1">
                  {RBAC_COPY.rolesTab.overrideSectionLabel(
                    overrideCustomCount,
                  )}
                </span>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span
                      className="inline-flex cursor-help text-muted-foreground/70"
                      onClick={(e) => e.stopPropagation()}
                      aria-label="About per-entity overrides"
                    >
                      <Info className="size-3.5" />
                    </span>
                  </TooltipTrigger>
                  <TooltipContent className="max-w-xs">
                    {RBAC_COPY.scopeGroupTooltips.override}
                  </TooltipContent>
                </Tooltip>
              </CollapsibleTrigger>
              <CollapsibleContent className="space-y-5 pt-4">
                {visibleOverrides.map((s) => (
                  <RoleScopeGroup
                    key={s}
                    scope={s}
                    roles={grouped.get(s) ?? []}
                    permissions={permissions}
                    roleDetails={roleDetails}
                    focusedRoleID={focusedRoleID}
                    viewMode={viewMode}
                    onEdit={setEditing}
                    onClone={setCloning}
                    onDelete={async (r) => {
                      if (
                        !window.confirm(
                          `Delete role "${r.DisplayName}" (${r.Name})? This cannot be undone.`,
                        )
                      )
                        return;
                      try {
                        await rbacService.deleteRole(r.ID);
                        await reload();
                      } catch (e) {
                        setError(
                          e instanceof Error
                            ? e.message
                            : "Failed to delete",
                        );
                      }
                    }}
                  />
                ))}
              </CollapsibleContent>
            </Collapsible>
          )}
        </div>
      )}

      {(creating || editing || cloning) && (
        <RoleEditor
          role={editing}
          cloneFrom={cloning}
          defaultScope={creating ? creatingDefaultScope : null}
          roles={roles}
          roleDetails={roleDetails}
          defaultOrganizationID={resolvedOrganizationID}
          onClose={() => {
            setCreating(false);
            setCreatingDefaultScope(null);
            setEditing(null);
            setCloning(null);
          }}
          onSaved={async () => {
            setCreating(false);
            setCreatingDefaultScope(null);
            setEditing(null);
            setCloning(null);
            await reload();
          }}
        />
      )}

      {wizardOpen && (
        <CreateRoleWizard
          roles={roles}
          permissions={permissions}
          defaultOrganizationID={resolvedOrganizationID}
          onClose={() => setWizardOpen(false)}
          onSaved={async () => {
            setWizardOpen(false);
            await reload();
          }}
        />
      )}
    </section>
  );
}

function RoleScopeGroup({
  scope,
  roles,
  permissions,
  roleDetails,
  focusedRoleID,
  viewMode,
  onEdit,
  onClone,
  onDelete,
}: {
  scope: ScopeKind;
  roles: RBACRole[];
  permissions: RBACPermission[];
  roleDetails: Map<number, RBACRoleDetail>;
  focusedRoleID: number | null;
  viewMode: "list" | "tree";
  onEdit: (r: RBACRole) => void;
  onClone: (r: RBACRole) => void;
  onDelete: (r: RBACRole) => void;
}) {
  const treeRoots = useMemo(
    () => buildRoleTree(roles, roleDetails),
    [roles, roleDetails],
  );

  return (
    <div className="rounded-lg border bg-card">
      <div className="flex items-center justify-between border-b px-4 py-2.5">
        <div className="flex items-center gap-2">
          <ScopeBadge scope={scope} />
          <span className="text-sm font-medium">{SCOPE_LABEL[scope]} roles</span>
          <span className="text-xs text-muted-foreground">
            · {roles.length}
          </span>
        </div>
      </div>
      {viewMode === "tree" ? (
        <div className="divide-y">
          {treeRoots.map((node) => (
            <RoleTreeNode
              key={`${node.role.ID}:${node.depth}`}
              node={node}
              permissions={permissions}
              roleDetails={roleDetails}
              focusedRoleID={focusedRoleID}
              onEdit={onEdit}
              onClone={onClone}
              onDelete={onDelete}
            />
          ))}
        </div>
      ) : (
        <ul className="divide-y">
          {roles.map((r) => (
            <RoleRow
              key={r.ID}
              role={r}
              detail={roleDetails.get(r.ID)}
              permissions={permissions}
              focusedRoleID={focusedRoleID}
              onEdit={onEdit}
              onClone={onClone}
              onDelete={onDelete}
            />
          ))}
        </ul>
      )}
    </div>
  );
}

function RoleRow({
  role,
  detail,
  permissions,
  focusedRoleID,
  onEdit,
  onClone,
  onDelete,
  depth = 0,
}: {
  role: RBACRole;
  detail?: RBACRoleDetail;
  permissions: RBACPermission[];
  focusedRoleID: number | null;
  onEdit: (r: RBACRole) => void;
  onClone: (r: RBACRole) => void;
  onDelete: (r: RBACRole) => void;
  depth?: number;
}) {
  const counts = rolePermissionCounts(role, detail);
  const chips = rolePermissionChips(role, detail, permissions);
  const [expanded, setExpanded] = useState(false);
  return (
    <li
      id={`rbac-role-${role.ID}`}
      aria-current={role.ID === focusedRoleID ? "true" : undefined}
      className={cn(
        "flex items-start justify-between gap-4 px-4 py-3 transition-colors",
        role.ID === focusedRoleID &&
          "bg-primary/5 ring-1 ring-inset ring-primary/30",
      )}
      style={depth > 0 ? { paddingLeft: `${1 + depth * 1.25}rem` } : undefined}
    >
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-2">
          {depth > 0 && (
            <span className="h-5 w-4 border-l border-t border-border" />
          )}
          <span className="font-medium">{role.DisplayName || role.Name}</span>
          <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
            {role.Name}
          </code>
          {role.IsSystem ? (
            <Badge variant="secondary" className="gap-1">
              <Lock className="size-3" /> System
            </Badge>
          ) : (
            <Badge variant="outline">Custom</Badge>
          )}
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 gap-1 px-1.5 text-[10px] text-muted-foreground"
            onClick={() => setExpanded((open) => !open)}
            disabled={counts.effective === 0}
            aria-expanded={expanded}
          >
            {counts.direct} direct + {counts.inherited} inherited
            <ChevronDown
              className={cn(
                "size-3 transition-transform",
                expanded && "rotate-180",
              )}
            />
          </Button>
          {role.OrganizationID != null && (
            <Badge variant="outline" className="text-[10px]">
              org #{role.OrganizationID}
            </Badge>
          )}
        </div>
        {role.Description && (
          <p className="mt-1 text-sm text-muted-foreground">
            {role.Description}
          </p>
        )}
        {expanded && (
          <div className="mt-2 flex flex-wrap gap-1.5">
            {chips.map((chip) => (
              <Badge
                key={`${chip.id}:${chip.inherited ? "inherited" : "direct"}`}
                variant={chip.inherited ? "outline" : "secondary"}
                className="font-mono text-[10px]"
              >
                {chip.name}
              </Badge>
            ))}
          </div>
        )}
      </div>
      {!role.IsSystem && (
        <div className="flex shrink-0 items-center gap-1">
          <Button
            variant="ghost"
            size="sm"
            onClick={() => onEdit(role)}
            className="h-8"
          >
            <Pencil className="mr-1.5 size-3.5" /> Edit
          </Button>
          <Button
            variant="ghost"
            size="sm"
            onClick={() => onDelete(role)}
            className="h-8 text-destructive hover:text-destructive"
          >
            <Trash2 className="size-3.5" />
          </Button>
          {/*
            Duplicate is this menu's only item and it ends in CreateRole, which
            the freeze refuses — so the whole menu goes, rather than leaving an
            overflow button that opens onto nothing.

            Edit and Delete above deliberately STAY. The freeze refuses three
            writers (CreateRole, AddRoleHierarchy, AttachScopeRole); editing and
            deleting a custom role that already exists is not among them, and it
            is the only way off those roles before Phase 7 drops the table.
          */}
          <div className="inline-flex" hidden={ROLE_MODEL_FROZEN}>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={ROLE_MODEL_FROZEN}
                  title={ROLE_MODEL_FROZEN ? ROLE_MODEL_FROZEN_NOTICE : undefined}
                  className="h-8 w-8 px-0"
                >
                  <MoreHorizontal className="size-3.5" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem
                  disabled={ROLE_MODEL_FROZEN}
                  onSelect={() => {
                    if (ROLE_MODEL_FROZEN) return;
                    onClone(role);
                  }}
                >
                  <Copy className="size-3.5" />
                  Duplicate
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </div>
      )}
    </li>
  );
}

function RoleTreeNode({
  node,
  permissions,
  roleDetails,
  focusedRoleID,
  onEdit,
  onClone,
  onDelete,
}: {
  node: RoleTreeNodeData;
  permissions: RBACPermission[];
  roleDetails: Map<number, RBACRoleDetail>;
  focusedRoleID: number | null;
  onEdit: (r: RBACRole) => void;
  onClone: (r: RBACRole) => void;
  onDelete: (r: RBACRole) => void;
}) {
  return (
    <div>
      <RoleRow
        role={node.role}
        detail={roleDetails.get(node.role.ID)}
        permissions={permissions}
        focusedRoleID={focusedRoleID}
        onEdit={onEdit}
        onClone={onClone}
        onDelete={onDelete}
        depth={node.depth}
      />
      {node.children.map((child) => (
        <RoleTreeNode
          key={`${child.role.ID}:${child.depth}`}
          node={child}
          permissions={permissions}
          roleDetails={roleDetails}
          focusedRoleID={focusedRoleID}
          onEdit={onEdit}
          onClone={onClone}
          onDelete={onDelete}
        />
      ))}
    </div>
  );
}

export function RoleEditor({
  role,
  cloneFrom,
  defaultScope,
  roles,
  roleDetails,
  defaultOrganizationID,
  onClose,
  onSaved,
}: {
  role: RBACRole | null;
  cloneFrom?: RBACRole | null;
  defaultScope?: ScopeKind | null;
  roles: RBACRole[];
  roleDetails: Map<number, RBACRoleDetail>;
  defaultOrganizationID: number | null;
  onClose: () => void;
  onSaved: () => void | Promise<void>;
}) {
  const isEdit = role != null;
  const isClone = !isEdit && cloneFrom != null;
  const sourceRole = role ?? cloneFrom ?? null;
  const initialDetail = sourceRole
    ? (roleDetails.get(sourceRole.ID) ?? null)
    : null;
  const callerOrganizationID = useAuth((state) => state.user?.organization_id);
  const [name, setName] = useState(() =>
    isClone && cloneFrom
      ? cloneRoleMachineName(cloneFrom, roles)
      : role?.Name ?? "",
  );
  const [display, setDisplay] = useState(() =>
    isClone && cloneFrom
      ? `Copy of ${cloneFrom.DisplayName || String(cloneFrom.Name)}`
      : role?.DisplayName ?? "",
  );
  const [description, setDescription] = useState(sourceRole?.Description ?? "");
  const [scope, setScope] = useState<ScopeKind>(
    sourceRole?.ScopeKind ?? defaultScope ?? "org",
  );
  const [orgID] = useState<string>(
    sourceRole?.OrganizationID != null
      ? String(sourceRole.OrganizationID)
      : sourceRole != null
        ? ""
      : defaultOrganizationID != null
        ? String(defaultOrganizationID)
      : callerOrganizationID != null
        ? String(callerOrganizationID)
        : "",
  );
  const [perms, setPerms] = useState<RBACPermission[]>([]);
  const [selected, setSelected] = useState<Set<number>>(
    () =>
      new Set(
        initialDetail?.direct_permission_ids ?? sourceRole?.PermissionIDs ?? [],
      ),
  );
  const [inheritIDs, setInheritIDs] = useState<Set<number>>(
    () =>
      new Set(initialDetail?.inherits_from?.map((ref) => ref.role_id) ?? []),
  );
  const [detail, setDetail] = useState<RBACRoleDetail | null>(initialDetail);
  const [editorDetails, setEditorDetails] =
    useState<Map<number, RBACRoleDetail>>(roleDetails);
  const [permSearch, setPermSearch] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [nameCollision, setNameCollision] = useState<RBACRole | null>(null);
  const [collisionLoading, setCollisionLoading] = useState(false);
  const [collisionError, setCollisionError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [permsLoading, setPermsLoading] = useState(true);
  const [detailsLoading, setDetailsLoading] = useState(false);
  const trimmedName = name.trim();
  const parsedOrgID = parseInt(orgID, 10);
  const createOrganizationID =
    Number.isFinite(parsedOrgID) && parsedOrgID > 0 ? parsedOrgID : undefined;

  useEffect(() => {
    setPermsLoading(true);
    rbacService
      .listPermissions()
      .then(setPerms)
      .catch((e) =>
        setError(e instanceof Error ? e.message : "Failed to load permissions"),
      )
      .finally(() => setPermsLoading(false));
  }, []);

  useEffect(() => {
    let cancelled = false;
    setDetailsLoading(true);
    const sameScopeRoles = roles.filter((r) => r.ScopeKind === scope);
    const missing = new Map<number, RBACRole>();
    for (const candidate of sameScopeRoles) {
      if (!roleDetails.has(candidate.ID)) missing.set(candidate.ID, candidate);
    }
    if (sourceRole != null && !roleDetails.has(sourceRole.ID)) {
      missing.set(sourceRole.ID, sourceRole);
    }
    Promise.all(
      [...missing.values()].map((r) =>
        rbacService.getRole(r.ID).catch(() => null),
      ),
    )
      .then((fetched) => {
        if (cancelled) return;
        const next = new Map(roleDetails);
        for (const d of fetched) {
          if (d) next.set(d.ID, d);
        }
        setEditorDetails(next);
        const current = sourceRole ? next.get(sourceRole.ID) ?? null : null;
        setDetail(current);
        if (current) {
          setSelected(new Set(current.direct_permission_ids ?? []));
          setInheritIDs(
            new Set(current.inherits_from?.map((ref) => ref.role_id) ?? []),
          );
        }
      })
      .finally(() => {
        if (!cancelled) setDetailsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [roleDetails, roles, scope, sourceRole]);

  useEffect(() => {
    if (isEdit) {
      setNameCollision(null);
      setCollisionError(null);
      setCollisionLoading(false);
      return;
    }
    if (trimmedName.length < 2) {
      setNameCollision(null);
      setCollisionError(null);
      setCollisionLoading(false);
      return;
    }

    let cancelled = false;
    setCollisionLoading(true);
    setCollisionError(null);
    findRoleNameCollision(scope, createOrganizationID, trimmedName)
      .then((collision) => {
        if (!cancelled) setNameCollision(collision);
      })
      .catch(() => {
        if (!cancelled) {
          setNameCollision(null);
          setCollisionError("Could not check whether this role name exists.");
        }
      })
      .finally(() => {
        if (!cancelled) setCollisionLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [createOrganizationID, isEdit, scope, trimmedName]);

  const groupedPerms = useMemo(() => {
    const filtered = perms.filter((p) => p.ScopeKind === scope);
    const q = permSearch.trim().toLowerCase();
    const matched = q
      ? filtered.filter(
          (p) =>
            p.Name.toLowerCase().includes(q) ||
            p.Description.toLowerCase().includes(q),
        )
      : filtered;
    return groupBy(matched, (p) => p.Resource);
  }, [perms, scope, permSearch]);

  const sameScopeRoles = useMemo(
    () => roles.filter((r) => r.ScopeKind === scope),
    [roles, scope],
  );

  const blockedDescendants = useMemo(() => {
    if (!role) return new Set<number>();
    return descendantRoleIDs(role.ID, sameScopeRoles, editorDetails);
  }, [role, sameScopeRoles, editorDetails]);

  const parentOptions = useMemo(() => {
    return sameScopeRoles.filter((candidate) => {
      if (role && candidate.ID === role.ID) return false;
      if (blockedDescendants.has(candidate.ID)) return false;
      return true;
    });
  }, [sameScopeRoles, role, blockedDescendants]);

  const inheritedPermissionIDs = useMemo(() => {
    const out = new Set<number>();
    for (const parentID of inheritIDs) {
      const parentDetail = editorDetails.get(parentID);
      for (const id of parentDetail?.effective_permission_ids ?? []) {
        out.add(id);
      }
    }
    return out;
  }, [inheritIDs, editorDetails]);

  const directCount = selected.size;
  const inheritedOnlyCount = [...inheritedPermissionIDs].filter(
    (id) => !selected.has(id),
  ).length;
  const effectiveCount = new Set([
    ...selected,
    ...inheritedPermissionIDs,
  ]).size;
  const inheritSource = [...inheritIDs]
    .map((id) => editorDetails.get(id))
    .filter((d): d is RBACRoleDetail => d != null)
    .map((d) => d.DisplayName || String(d.Name))
    .join(", ");

  const submit = async () => {
    setError(null);
    setSaving(true);
    try {
      const permission_ids = Array.from(selected);
      if (isEdit && role) {
        await rbacService.updateRole(role.ID, {
          display_name: display,
          description: description || null,
          permission_ids,
        });
        const original = new Set(
          detail?.inherits_from?.map((ref) => ref.role_id) ?? [],
        );
        const next = inheritIDs;
        await Promise.all([
          ...[...next]
            .filter((id) => !original.has(id))
            .map((id) => rbacService.addRoleInheritance(role.ID, id)),
          ...[...original]
            .filter((id) => !next.has(id))
            .map((id) => rbacService.deleteRoleInheritance(role.ID, id)),
        ]);
      } else {
        if (!trimmedName) throw new Error("Machine name is required");
        if (!display.trim()) throw new Error("Display name is required");
        const collision = await findRoleNameCollision(
          scope,
          createOrganizationID,
          trimmedName,
        );
        if (collision) {
          setNameCollision(collision);
          throw new Error(roleCollisionMessage(collision, trimmedName));
        }
        const created = await rbacService.createRole({
          name: trimmedName,
          display_name: display.trim(),
          description: description || undefined,
          scope_kind: scope,
          organization_id: createOrganizationID,
          permission_ids,
        });
        await Promise.all(
          [...inheritIDs].map((id) =>
            rbacService.addRoleInheritance(created.ID, id),
          ),
        );
      }
      await onSaved();
    } catch (e) {
      setError(e instanceof Error ? e.message : "Save failed");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogContent className="max-w-3xl">
        <DialogHeader>
          <DialogTitle>
            {isEdit
              ? `Edit role - ${role.DisplayName}`
              : isClone && cloneFrom
                ? `Duplicate role - ${cloneFrom.DisplayName || String(cloneFrom.Name)}`
                : "New custom role"}
          </DialogTitle>
          <DialogDescription>
            {isEdit
              ? "Update the role's display, description, and permission set."
              : isClone
                ? "Review the copied permissions and inheritance before creating the new role."
                : "Roles bundle permissions for a single scope and organization."}
          </DialogDescription>
        </DialogHeader>

        {error && <ErrorBanner message={error} />}

        <div className="grid gap-4">
          {!isEdit && (
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Machine name" hint="lowercase, e.g. qa_reviewer">
                <Input
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="qa_reviewer"
                />
              </Field>
              <Field label="Scope">
                <ScopeSelect
                  value={scope}
                  onValueChange={setScope}
                  excludePlatform
                  disabled={isClone}
                />
              </Field>
              {/* TODO: show an organization picker when multi-tenant installs are configurable. */}
              <Field label="Display name">
                <Input
                  value={display}
                  onChange={(e) => setDisplay(e.target.value)}
                  placeholder="QA Reviewer"
                />
              </Field>
              {(collisionLoading || nameCollision || collisionError) && (
                <div className="sm:col-span-2">
                  {collisionLoading ? (
                    <p className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
                      <Loader2 className="size-3 animate-spin" />
                      Checking role name
                    </p>
                  ) : nameCollision ? (
                    <div className="flex gap-2 rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">
                      <AlertCircle className="mt-0.5 size-3.5 shrink-0" />
                      <span>
                        {roleCollisionMessage(nameCollision, trimmedName)}
                      </span>
                    </div>
                  ) : collisionError ? (
                    <p className="text-xs text-muted-foreground">
                      {collisionError}
                    </p>
                  ) : null}
                </div>
              )}
            </div>
          )}
          {isEdit && (
            <Field label="Display name">
              <Input
                value={display}
                onChange={(e) => setDisplay(e.target.value)}
                disabled={role?.IsSystem}
              />
            </Field>
          )}

          <Field label="Description">
            <Textarea
              rows={2}
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder="What does this role allow?"
              disabled={role?.IsSystem}
            />
          </Field>

          <div>
            <div className="mb-2 flex items-center justify-between gap-2">
              <Label className="text-xs font-medium">
                Inherits from
                <span className="ml-1.5 text-muted-foreground">
                  ({inheritIDs.size} selected)
                </span>
              </Label>
              {detailsLoading && (
                <span className="inline-flex items-center text-[11px] text-muted-foreground">
                  <Loader2 className="mr-1 size-3 animate-spin" /> Loading
                </span>
              )}
            </div>
            <div className="max-h-32 overflow-auto rounded border bg-muted/20 p-2">
              {role?.IsSystem ? (
                <p className="px-2 py-4 text-center text-xs text-muted-foreground">
                  System role hierarchy is managed by seed migrations.
                </p>
              ) : parentOptions.length === 0 ? (
                <p className="px-2 py-4 text-center text-xs text-muted-foreground">
                  No same-scope parent roles are available.
                </p>
              ) : (
                <div className="grid gap-1 sm:grid-cols-2">
                  {parentOptions.map((candidate) => {
                    const ownerBlocked =
                      candidate.IsSystem && candidate.Name === "owner";
                    const checked = inheritIDs.has(candidate.ID);
                    const row = (
                      <label
                        className={cn(
                          "flex items-center gap-2 rounded px-2 py-1.5 text-xs",
                          ownerBlocked
                            ? "cursor-not-allowed opacity-50"
                            : "cursor-pointer hover:bg-background",
                          checked && !ownerBlocked && "bg-background",
                        )}
                      >
                        <Checkbox
                          checked={checked}
                          disabled={ownerBlocked}
                          onCheckedChange={(value) => {
                            const next = new Set(inheritIDs);
                            if (value === true) next.add(candidate.ID);
                            else next.delete(candidate.ID);
                            setInheritIDs(next);
                          }}
                        />
                        <span className="min-w-0 flex-1">
                          <span className="block truncate font-medium">
                            {candidate.DisplayName || candidate.Name}
                          </span>
                          <code className="block truncate font-mono text-[10px] text-muted-foreground">
                            {candidate.Name}
                          </code>
                        </span>
                        {candidate.IsSystem && (
                          <Badge variant="secondary" className="text-[10px]">
                            System
                          </Badge>
                        )}
                      </label>
                    );
                    if (!ownerBlocked) {
                      return <div key={candidate.ID}>{row}</div>;
                    }
                    return (
                      <Tooltip key={candidate.ID}>
                        <TooltipTrigger asChild>{row}</TooltipTrigger>
                        <TooltipContent>
                          owner is a lifecycle role (see plan §6.10)
                        </TooltipContent>
                      </Tooltip>
                    );
                  })}
                </div>
              )}
            </div>
          </div>

          <div>
            <div className="mb-2 flex items-center justify-between gap-2">
              <Label className="text-xs font-medium">
                Permissions
                <span className="ml-1.5 text-muted-foreground">
                  ({directCount} direct + {inheritedOnlyCount} inherited ={" "}
                  {effectiveCount} effective ·{" "}
                  {[...groupedPerms.values()].reduce(
                    (a, b) => a + b.length,
                    0,
                  )}{" "}
                  visible)
                </span>
              </Label>
              <div className="relative">
                <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  value={permSearch}
                  onChange={(e) => setPermSearch(e.target.value)}
                  placeholder="Filter permissions"
                  className="h-8 w-56 pl-7 text-xs"
                />
              </div>
            </div>
            <div className="max-h-72 overflow-auto rounded border bg-muted/30 p-3">
              {permsLoading ? (
                <LoadingBlock compact />
              ) : groupedPerms.size === 0 ? (
                <p className="py-6 text-center text-xs text-muted-foreground">
                  No permissions match the current scope and filter.
                </p>
              ) : (
                <div className="space-y-3">
                  {[...groupedPerms.entries()].map(([resource, list]) => (
                    <fieldset key={resource}>
                      <legend className="mb-1 text-[10px] font-semibold uppercase tracking-wide text-muted-foreground">
                        {resource}
                      </legend>
                      <div className="grid grid-cols-1 gap-1 sm:grid-cols-2">
                        {list.map((p) => {
                          const isDirect = selected.has(p.ID);
                          const isInherited = inheritedPermissionIDs.has(p.ID);
                          const locked = isInherited && !isDirect;
                          return (
                            <label
                              key={p.ID}
                              className={cn(
                                "flex items-start gap-2 rounded px-2 py-1.5 text-xs",
                                locked
                                  ? "cursor-default bg-background/70"
                                  : "cursor-pointer hover:bg-background",
                                isDirect && "bg-background",
                              )}
                            >
                              <Checkbox
                                checked={isDirect || isInherited}
                                disabled={locked || role?.IsSystem}
                                onCheckedChange={(value) => {
                                  const next = new Set(selected);
                                  if (value === true) next.add(p.ID);
                                  else next.delete(p.ID);
                                  setSelected(next);
                                }}
                                className="mt-0.5"
                              />
                              <span className="min-w-0 flex-1">
                                <span className="flex flex-wrap items-center gap-1.5">
                                  <span className="font-mono text-[11px] leading-tight">
                                    {p.Action}
                                  </span>
                                  {isInherited && (
                                    <Badge
                                      variant="outline"
                                      className="h-4 px-1 text-[10px]"
                                    >
                                      from {inheritSource || "parent"}
                                    </Badge>
                                  )}
                                  {locked && (
                                    <Tooltip>
                                      <TooltipTrigger asChild>
                                        <Info className="size-3 text-muted-foreground" />
                                      </TooltipTrigger>
                                      <TooltipContent>
                                        inherited-only permission
                                      </TooltipContent>
                                    </Tooltip>
                                  )}
                                </span>
                                {p.Description && (
                                  <span className="block text-[10px] text-muted-foreground">
                                    {p.Description}
                                  </span>
                                )}
                              </span>
                            </label>
                          );
                        })}
                      </div>
                    </fieldset>
                  ))}
                </div>
              )}
            </div>
          </div>
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={saving}>
            Cancel
          </Button>
          <Button
            onClick={submit}
            disabled={saving || role?.IsSystem || (!isEdit && !!nameCollision)}
          >
            {saving ? (
              <>
                <Loader2 className="mr-1.5 size-4 animate-spin" /> Saving…
              </>
            ) : isEdit ? (
              "Save changes"
            ) : (
              "Create role"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// ── Permissions tab ─────────────────────────────────────────────────

function PermissionsTab({
  onOpenRole,
}: {
  onOpenRole: (roleID: number) => void;
}) {
  const [perms, setPerms] = useState<RBACPermission[]>([]);
  const [roles, setRoles] = useState<RBACRole[]>([]);
  const [scope, setScope] = useState<ScopeKind | "all">("all");
  const [query, setQuery] = useState("");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [selectedPermission, setSelectedPermission] =
    useState<RBACPermission | null>(null);
  const [directGrants, setDirectGrants] = useState<RBACPermissionRoleGrant[]>(
    [],
  );
  const [inheritedGrants, setInheritedGrants] = useState<
    RBACPermissionInheritedRoleGrant[]
  >([]);
  const [grantLoading, setGrantLoading] = useState(false);
  const [grantError, setGrantError] = useState<string | null>(null);

  const reload = async () => {
    setLoading(true);
    setError(null);
    try {
      const [permissionList, roleList] = await Promise.all([
        rbacService.listPermissions(),
        rbacService.listRoles(),
      ]);
      setPerms(permissionList);
      setRoles(roleList);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to load permissions");
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void reload();
  }, []);

  const rolesByID = useMemo(() => {
    return new Map(roles.map((role) => [role.ID, role]));
  }, [roles]);

  const directGrantCounts = useMemo(() => {
    const counts = new Map<number, number>();
    for (const role of roles) {
      for (const permissionID of role.PermissionIDs ?? []) {
        counts.set(permissionID, (counts.get(permissionID) ?? 0) + 1);
      }
    }
    return counts;
  }, [roles]);

  const openPermissionGrants = async (permission: RBACPermission) => {
    setSelectedPermission(permission);
    setDirectGrants([]);
    setInheritedGrants([]);
    setGrantError(null);
    setGrantLoading(true);
    try {
      const grants = await rbacService.listPermissionRoles(permission.ID);
      setDirectGrants(grants.direct);
      setInheritedGrants(grants.inherited);
    } catch (e) {
      setGrantError(e instanceof Error ? e.message : "Failed to load grants");
    } finally {
      setGrantLoading(false);
    }
  };

  const closePermissionGrants = () => {
    setSelectedPermission(null);
    setDirectGrants([]);
    setInheritedGrants([]);
    setGrantError(null);
  };

  const visible = useMemo(() => {
    const q = query.trim().toLowerCase();
    return perms.filter((p) => {
      if (scope !== "all" && p.ScopeKind !== scope) return false;
      if (!q) return true;
      return (
        p.Name.toLowerCase().includes(q) ||
        p.Description.toLowerCase().includes(q) ||
        p.Resource.toLowerCase().includes(q) ||
        p.Action.toLowerCase().includes(q)
      );
    });
  }, [perms, scope, query]);

  const stats = useMemo(() => {
    const byScope = new Map<ScopeKind, number>();
    perms.forEach((p) => byScope.set(p.ScopeKind, (byScope.get(p.ScopeKind) ?? 0) + 1));
    const resources = new Set(perms.map((p) => `${p.ScopeKind}/${p.Resource}`)).size;
    return { total: perms.length, byScope, resources };
  }, [perms]);

  // Group visible perms by (scope, resource) for a cleaner read.
  const groupedByScopeResource = useMemo(() => {
    const out = new Map<ScopeKind, Map<string, RBACPermission[]>>();
    for (const p of visible) {
      const inner = out.get(p.ScopeKind) ?? new Map<string, RBACPermission[]>();
      const arr = inner.get(p.Resource) ?? [];
      arr.push(p);
      inner.set(p.Resource, arr);
      out.set(p.ScopeKind, inner);
    }
    return out;
  }, [visible]);

  return (
    <section className="space-y-4">
      <StatsRow
        items={[
          { label: "Total permissions", value: stats.total },
          { label: "Resource types", value: stats.resources },
          { label: "Scopes", value: stats.byScope.size },
        ]}
      />

      <Toolbar
        query={query}
        onQuery={setQuery}
        scope={scope}
        onScope={setScope}
        onRefresh={reload}
        searchPlaceholder="Search permission, resource, or action"
      />

      {error && <ErrorBanner message={error} />}

      {loading ? (
        <LoadingBlock />
      ) : visible.length === 0 ? (
        <EmptyState
          icon={Shield}
          title={
            perms.length === 0 ? "No permissions available" : "No permissions match"
          }
          message={
            perms.length === 0
              ? "The permission catalog is empty. Run migrations and refresh the catalog."
              : "No permission matches the current search and scope filter."
          }
          action={
            perms.length > 0 ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setQuery("");
                  setScope("all");
                }}
              >
                Clear filters
              </Button>
            ) : (
              <Button variant="outline" size="sm" onClick={reload}>
                <RefreshCw className="mr-1.5 size-3.5" /> Refresh
              </Button>
            )
          }
        />
      ) : (
        <PermissionsScopeSections
          groupedByScopeResource={groupedByScopeResource}
          renderScopeCard={(s) => {
            const byResource =
              groupedByScopeResource.get(s) ?? new Map<string, RBACPermission[]>();
            return (
              <Card key={s} className="gap-3 py-4">
                <CardHeader className="px-4 [.border-b]:pb-3">
                  <CardTitle className="flex items-center gap-2 text-sm">
                    <ScopeBadge scope={s} />
                    <span>{SCOPE_LABEL[s]}</span>
                    <span className="text-xs font-normal text-muted-foreground">
                      ·{" "}
                      {[...byResource.values()].reduce(
                        (a, b) => a + b.length,
                        0,
                      )}{" "}
                      permissions
                    </span>
                  </CardTitle>
                </CardHeader>
                <CardContent className="px-4">
                  <div className="space-y-3">
                    {[...byResource.entries()]
                      .sort(([a], [b]) => a.localeCompare(b))
                      .map(([resource, list]) => (
                        <div key={resource}>
                          <div className="mb-1.5 text-[10px] font-semibold uppercase tracking-wide text-muted-foreground">
                            {resource}
                          </div>
                          <div className="grid gap-1 sm:grid-cols-2">
                            {list.map((p) => {
                              const grantCount =
                                directGrantCounts.get(p.ID) ?? 0;
                              const callSiteCount = p.CallSiteCount ?? 0;
                              return (
                                <button
                                  key={p.ID}
                                  type="button"
                                  onClick={() => void openPermissionGrants(p)}
                                  className="rounded border border-border/60 bg-muted/30 px-2.5 py-1.5 text-left transition-colors hover:border-primary/40 hover:bg-accent/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                                >
                                  <div className="flex flex-wrap items-center justify-between gap-2">
                                    <code className="font-mono text-[11px]">
                                      {p.Action}
                                    </code>
                                    <span
                                      className="flex flex-wrap gap-1"
                                      onClick={(e) => e.stopPropagation()}
                                    >
                                      <Tooltip>
                                        <TooltipTrigger asChild>
                                          <Badge
                                            variant={
                                              grantCount > 0
                                                ? "secondary"
                                                : "outline"
                                            }
                                            className="cursor-help text-[10px]"
                                          >
                                            Granted by {grantCount}{" "}
                                            {grantCount === 1 ? "role" : "roles"}
                                          </Badge>
                                        </TooltipTrigger>
                                        <TooltipContent className="max-w-xs">
                                          {RBAC_COPY.permissionsTab.grantedByTooltip}
                                        </TooltipContent>
                                      </Tooltip>
                                      <Tooltip>
                                        <TooltipTrigger asChild>
                                          <Badge
                                            variant={
                                              callSiteCount > 0
                                                ? "secondary"
                                                : "outline"
                                            }
                                            className="cursor-help text-[10px]"
                                          >
                                            {callSiteCount > 0
                                              ? RBAC_COPY.permissionsTab.usedByLabel(
                                                  callSiteCount,
                                                )
                                              : RBAC_COPY.permissionsTab.usedByZero}
                                          </Badge>
                                        </TooltipTrigger>
                                        <TooltipContent className="max-w-xs">
                                          {RBAC_COPY.permissionsTab.usedByTooltip}
                                        </TooltipContent>
                                      </Tooltip>
                                    </span>
                                  </div>
                                  {p.Description && (
                                    <p className="mt-0.5 text-[11px] text-muted-foreground">
                                      {p.Description}
                                    </p>
                                  )}
                                </button>
                              );
                            })}
                          </div>
                        </div>
                      ))}
                  </div>
                </CardContent>
              </Card>
            );
          }}
        />
      )}

      <Dialog
        open={selectedPermission != null}
        onOpenChange={(open) => {
          if (!open) closePermissionGrants();
        }}
      >
        {selectedPermission && (
          <DialogContent className="max-w-2xl overflow-hidden">
            <DialogHeader>
              <DialogTitle>Granted by roles</DialogTitle>
              <DialogDescription>
                {selectedPermission.Name}
              </DialogDescription>
            </DialogHeader>

            <div className="flex flex-wrap gap-2">
              <Badge variant="secondary">{directGrants.length} direct</Badge>
              <Badge variant="outline">
                {inheritedGrants.length} inherited
              </Badge>
            </div>

            {grantError && <ErrorBanner message={grantError} />}

            {grantLoading ? (
              <LoadingBlock compact />
            ) : (
              <div className="max-h-[50vh] space-y-3 overflow-y-auto">
                <GrantSection
                  title="Direct grants"
                  empty="This permission is not directly attached to any role."
                  grants={directGrants}
                  rolesByID={rolesByID}
                  onOpenRole={(roleID) => {
                    closePermissionGrants();
                    onOpenRole(roleID);
                  }}
                />
                <InheritedGrantSection
                  grants={inheritedGrants}
                  rolesByID={rolesByID}
                  onOpenRole={(roleID) => {
                    closePermissionGrants();
                    onOpenRole(roleID);
                  }}
                />
              </div>
            )}

            <DialogFooter>
              <Button variant="outline" onClick={closePermissionGrants}>
                Close
              </Button>
            </DialogFooter>
          </DialogContent>
        )}
      </Dialog>
    </section>
  );
}

// ── Assignments tab ─────────────────────────────────────────────────

function GrantSection({
  title,
  empty,
  grants,
  rolesByID,
  onOpenRole,
}: {
  title: string;
  empty: string;
  grants: RBACPermissionRoleGrant[];
  rolesByID: Map<number, RBACRole>;
  onOpenRole: (roleID: number) => void;
}) {
  return (
    <section className="rounded-lg border">
      <div className="border-b px-3 py-2 text-xs font-medium">{title}</div>
      {grants.length === 0 ? (
        <div className="p-3">
          <EmptyState
            compact
            icon={Shield}
            title="No direct grants"
            message={empty}
          />
        </div>
      ) : (
        <ul className="divide-y">
          {grants.map((grant) => {
            const role = rolesByID.get(grant.role_id);
            return (
              <li key={grant.role_id}>
                <button
                  type="button"
                  onClick={() => onOpenRole(grant.role_id)}
                  className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring"
                >
                  <RoleGrantSummary role={role} grant={grant} />
                  <ScopeBadge scope={grant.scope_kind} />
                </button>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}

function InheritedGrantSection({
  grants,
  rolesByID,
  onOpenRole,
}: {
  grants: RBACPermissionInheritedRoleGrant[];
  rolesByID: Map<number, RBACRole>;
  onOpenRole: (roleID: number) => void;
}) {
  return (
    <section className="rounded-lg border">
      <div className="border-b px-3 py-2 text-xs font-medium">Inherited by</div>
      {grants.length === 0 ? (
        <div className="p-3">
          <EmptyState
            compact
            icon={GitBranch}
            title="No inherited grants"
            message="No roles inherit this permission through hierarchy."
          />
        </div>
      ) : (
        <ul className="divide-y">
          {grants.map((grant) => {
            const role = rolesByID.get(grant.role_id);
            return (
              <li key={grant.role_id}>
                <button
                  type="button"
                  onClick={() => onOpenRole(grant.role_id)}
                  className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring"
                >
                  <div className="min-w-0">
                    <RoleGrantSummary role={role} grant={grant} />
                    {grant.via.length > 0 && (
                      <div className="mt-1 flex flex-wrap items-center gap-1">
                        <Badge variant="outline" className="text-[10px]">
                          via {viaLabel(grant.via)}
                        </Badge>
                      </div>
                    )}
                  </div>
                  <ScopeBadge scope={grant.scope_kind} />
                </button>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}

function RoleGrantSummary({
  role,
  grant,
}: {
  role: RBACRole | undefined;
  grant: RBACPermissionRoleGrant;
}) {
  return (
    <div className="min-w-0">
      <div className="flex flex-wrap items-center gap-2">
        <span className="font-medium">{role?.DisplayName || grant.role_name}</span>
        <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
          {grant.role_name}
        </code>
      </div>
      {role?.Description && (
        <p className="mt-1 line-clamp-2 text-sm text-muted-foreground">
          {role.Description}
        </p>
      )}
    </div>
  );
}

function AssignmentsTab() {
  const [scope, setScope] = useState<ScopeKind>("org");
  const [scopeID, setScopeID] = useState<string>("");
  const callerOrganizationID = useAuth((state) => state.user?.organization_id);
  const [resolvedOrganizationID, setResolvedOrganizationID] = useState<
    number | null
  >(null);
  const [assignments, setAssignments] = useState<RBACAssignment[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [adding, setAdding] = useState(false);
  const principalUsersRef = useRef<Map<number, PrincipalUserInfo>>(new Map());
  const [, refreshPrincipalLabels] = useState(0);

  const reload = async () => {
    setLoading(true);
    setError(null);
    try {
      let id: number | null = null;
      if (scope !== "platform") {
        const parsed = parseInt(scopeID, 10);
        if (!Number.isFinite(parsed) || parsed <= 0) {
          throw new Error("Scope ID must be a positive integer");
        }
        id = parsed;
      }
      const list = await rbacService.listAssignmentsByScope(scope, id);
      setAssignments(list);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to load");
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    if (callerOrganizationID != null) {
      setResolvedOrganizationID(callerOrganizationID);
      return;
    }
    let alive = true;
    rbacService
      .myPermissions()
      .then((snapshot) => {
        if (alive) setResolvedOrganizationID(organizationIDFromSnapshot(snapshot));
      })
      .catch(() => {
        if (alive) setResolvedOrganizationID(null);
      });
    return () => {
      alive = false;
    };
  }, [callerOrganizationID]);

  useEffect(() => {
    setError(null);
    if (scope === "platform") {
      setScopeID("");
      return;
    }
    if (scope === "org") {
      setScopeID(
        resolvedOrganizationID != null ? String(resolvedOrganizationID) : "",
      );
      return;
    }
    setScopeID("");
  }, [resolvedOrganizationID, scope]);

  useEffect(() => {
    if (scope === "platform" || scopeID) {
      void reload();
    } else {
      setAssignments([]);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scope, scopeID]);

  useEffect(() => {
    const userIDs = [
      ...new Set(
        assignments
          .filter((a) => a.PrincipalKind === "user")
          .map((a) => a.PrincipalID),
      ),
    ];
    if (userIDs.length === 0) return;

    const now = Date.now();
    const missing = userIDs.filter((id) => {
      const cached = principalUsersRef.current.get(id);
      return !cached || now - cached.fetchedAt > PRINCIPAL_CACHE_TTL_MS;
    });
    if (missing.length === 0) return;

    void userManagementService
      .listUsers({ ids: missing })
      .then((res) => {
        const wanted = new Set(missing);
        for (const u of res.data ?? []) {
          const id = Number(u.id);
          if (!Number.isFinite(id) || !wanted.has(id)) continue;
          principalUsersRef.current.set(id, {
            displayName: formatUserDisplayName(u, id),
            email: u.email,
            fetchedAt: Date.now(),
          });
          wanted.delete(id);
        }
        for (const id of wanted) {
          principalUsersRef.current.set(id, {
            displayName: `User #${id}`,
            fetchedAt: Date.now(),
          });
        }
        refreshPrincipalLabels((v) => v + 1);
      })
      .catch(() => {
        for (const id of missing) {
          principalUsersRef.current.set(id, {
            displayName: `User #${id}`,
            fetchedAt: Date.now(),
          });
        }
        refreshPrincipalLabels((v) => v + 1);
      });
  }, [assignments]);

  const canGrant = scope === "platform" || Boolean(scopeID);

  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-end gap-3 rounded-lg border bg-card p-3">
        <Field label="Scope" className="w-56">
          <ScopeSelect value={scope} onValueChange={setScope} />
        </Field>
        {scope === "org" && resolvedOrganizationID != null ? (
          <div className="space-y-1">
            <Label className="text-xs font-medium text-muted-foreground">
              Target
            </Label>
            <div className="flex h-9 items-center rounded-md border px-3 text-sm">
              Organization #{resolvedOrganizationID}
            </div>
          </div>
        ) : null}
        <Button
          variant="outline"
          size="sm"
          onClick={reload}
          disabled={loading || !canGrant}
        >
          <RefreshCw
            className={cn("mr-1.5 size-3.5", loading && "animate-spin")}
          />
          Refresh
        </Button>
        <Button
          size="sm"
          className="ml-auto"
          onClick={() => setAdding(true)}
          disabled={!canGrant}
        >
          <Plus className="mr-1.5 size-4" /> Grant role
        </Button>
      </div>

      {error && <ErrorBanner message={error} />}

      {canGrant && (
        <ScopeRoleGrantsPanel
          scopeKind={scope}
          scopeID={
            scope === "platform" ? null : parseInt(scopeID, 10) || null
          }
        />
      )}

      {!canGrant ? (
        <EmptyState
          icon={Shield}
          title="No organization context"
          message="Your account does not expose an organization ID for scoped RBAC assignments."
        />
      ) : loading ? (
        <LoadingBlock />
      ) : assignments.length === 0 ? (
        <EmptyState
          icon={CheckCircle2}
          title="No assignments at this target"
          message={`No principals have roles at ${SCOPE_LABEL[scope].toLowerCase()}${scopeID ? ` #${scopeID}` : ""}.`}
          action={
            <Button size="sm" onClick={() => setAdding(true)}>
              <Plus className="mr-1.5 size-4" /> Grant role
            </Button>
          }
        />
      ) : (
        <div className="overflow-hidden rounded-lg border">
          <table className="w-full text-sm">
            <thead className="bg-muted/40 text-left text-xs uppercase tracking-wide text-muted-foreground">
              <tr>
                <th className="px-3 py-2 font-medium">Principal</th>
                <th className="px-3 py-2 font-medium">Role</th>
                <th className="px-3 py-2 font-medium">Granted</th>
                <th className="px-3 py-2 font-medium">Expires</th>
                <th className="px-3 py-2 font-medium">Reason</th>
                <th className="px-3 py-2" />
              </tr>
            </thead>
            <tbody className="divide-y">
              {assignments.map((a) => (
                <tr key={a.ID}>
                  <td className="px-3 py-2.5">
                    <PrincipalCell
                      assignment={a}
                      users={principalUsersRef.current}
                    />
                  </td>
                  <td className="px-3 py-2.5">
                    <Badge>{a.RoleName}</Badge>
                  </td>
                  <td className="px-3 py-2.5 text-xs text-muted-foreground">
                    {new Date(a.GrantedAt).toLocaleString()}
                  </td>
                  <td className="px-3 py-2.5 text-xs text-muted-foreground">
                    {a.ExpiresAt ? new Date(a.ExpiresAt).toLocaleString() : "—"}
                  </td>
                  <td className="max-w-56 px-3 py-2.5 text-xs text-muted-foreground">
                    <span className="line-clamp-2">{a.Reason || "—"}</span>
                  </td>
                  <td className="px-3 py-2.5 text-right">
                    <Button
                      variant="ghost"
                      size="sm"
                      className="h-7 text-destructive hover:text-destructive"
                      onClick={async () => {
                        if (!window.confirm("Revoke this assignment?")) return;
                        try {
                          await rbacService.revoke(a.ID, {
                            principal_kind: a.PrincipalKind,
                            principal_id: a.PrincipalID,
                          });
                          await reload();
                        } catch (e) {
                          setError(
                            e instanceof Error
                              ? e.message
                              : "Failed to revoke",
                          );
                        }
                      }}
                    >
                      <Trash2 className="mr-1 size-3.5" /> Revoke
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {adding && (
        <AssignmentEditor
          defaultScope={scope}
          defaultScopeID={scope === "platform" ? null : parseInt(scopeID, 10) || null}
          onClose={() => setAdding(false)}
          onSaved={async () => {
            setAdding(false);
            await reload();
          }}
        />
      )}
    </section>
  );
}

function organizationIDFromSnapshot(snapshot: RBACSnapshot) {
  const assignmentID = snapshot.assignments.find(
    (assignment) => assignment.ScopeKind === "org" && assignment.ScopeID != null,
  )?.ScopeID;
  if (assignmentID != null) return assignmentID;
  for (const key of Object.keys(snapshot.permissions ?? {})) {
    const match = key.match(/^org:(\d+)$/);
    if (!match) continue;
    const id = Number(match[1]);
    if (Number.isInteger(id) && id > 0) return id;
  }
  return null;
}

// Audit tab

function AuditTab() {
  const [rows, setRows] = useState<RBACAuditEntry[]>([]);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [total, setTotal] = useState(0);
  const [actorKind, setActorKind] = useState<
    "all" | "user" | "api_key" | "system"
  >("all");
  const [actorID, setActorID] = useState("");
  const [action, setAction] = useState("all");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [selected, setSelected] = useState<RBACAuditEntry | null>(null);

  const actorFilter = auditActorFilter(actorKind, actorID);
  const activeFilters = [
    actorFilter ? `actor: ${actorFilter}` : "",
    action !== "all" ? `action: ${action}` : "",
    from ? `from: ${from}` : "",
    to ? `to: ${to}` : "",
  ].filter(Boolean);
  const totalPages = Math.max(1, Math.ceil(total / Math.max(pageSize, 1)));

  const load = async (nextPage = page) => {
    setLoading(true);
    setError(null);
    try {
      const response = await rbacService.listAudit({
        actor: actorFilter,
        action: action === "all" ? undefined : action,
        from: auditDateParam(from, false),
        to: auditDateParam(to, true),
        page: nextPage,
      });
      setRows(response.data ?? []);
      setPage(response.page || nextPage);
      setPageSize(response.page_size || 50);
      setTotal(response.total || 0);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to load audit log");
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load(1);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [actorKind, actorID, action, from, to]);

  const exportCsv = () => {
    const csv = auditRowsToCsv(rows);
    const url = URL.createObjectURL(
      new Blob([csv], { type: "text/csv;charset=utf-8" }),
    );
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = "tokamak-rbac-audit.csv";
    anchor.click();
    URL.revokeObjectURL(url);
  };

  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-end gap-3 rounded-lg border bg-card p-3">
        <Field label="Actor" className="w-40">
          <Select
            value={actorKind}
            onValueChange={(v) =>
              setActorKind(v as "all" | "user" | "api_key" | "system")
            }
          >
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">All actors</SelectItem>
              <SelectItem value="user">User</SelectItem>
              <SelectItem value="api_key">API key</SelectItem>
              <SelectItem value="system">System</SelectItem>
            </SelectContent>
          </Select>
        </Field>
        <Field label="Actor ID" className="w-36">
          <Input
            value={actorID}
            onChange={(e) => setActorID(e.target.value)}
            placeholder="42"
            disabled={actorKind === "all" || actorKind === "system"}
          />
        </Field>
        <Field label="Action" className="w-56">
          <Select value={action} onValueChange={setAction}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">All actions</SelectItem>
              {AUDIT_ACTIONS.map((name) => (
                <SelectItem key={name} value={name}>
                  {name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </Field>
        <Field label="From" className="w-40">
          <Input
            type="date"
            value={from}
            onChange={(e) => setFrom(e.target.value)}
          />
        </Field>
        <Field label="To" className="w-40">
          <Input type="date" value={to} onChange={(e) => setTo(e.target.value)} />
        </Field>
        <Button
          variant="outline"
          size="sm"
          onClick={() => void load(page)}
          disabled={loading}
        >
          <RefreshCw
            className={cn("mr-1.5 size-3.5", loading && "animate-spin")}
          />
          Refresh
        </Button>
        <Button
          variant="outline"
          size="sm"
          className="ml-auto"
          onClick={exportCsv}
          disabled={rows.length === 0}
        >
          <Download className="mr-1.5 size-3.5" /> CSV
        </Button>
      </div>

      {activeFilters.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {activeFilters.map((filter) => (
            <Badge key={filter} variant="outline">
              {filter}
            </Badge>
          ))}
        </div>
      )}

      {error && <ErrorBanner message={error} />}

      {loading ? (
        <LoadingBlock />
      ) : rows.length === 0 ? (
        <EmptyState
          icon={List}
          title={
            activeFilters.length > 0
              ? "No audit events match"
              : "No audit events yet"
          }
          message={
            activeFilters.length > 0
              ? "The audit log has no entries for the selected filters."
              : "Role and assignment changes will appear here after the first RBAC mutation."
          }
          action={
            activeFilters.length > 0 ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setActorKind("all");
                  setActorID("");
                  setAction("all");
                  setFrom("");
                  setTo("");
                }}
              >
                Clear filters
              </Button>
            ) : (
              <Button variant="outline" size="sm" onClick={() => void load(1)}>
                <RefreshCw className="mr-1.5 size-3.5" /> Refresh
              </Button>
            )
          }
        />
      ) : (
        <div className="overflow-hidden rounded-lg border">
          <table className="w-full text-sm">
            <thead className="bg-muted/40 text-left text-xs uppercase tracking-wide text-muted-foreground">
              <tr>
                <th className="px-3 py-2 font-medium">Occurred</th>
                <th className="px-3 py-2 font-medium">Actor</th>
                <th className="px-3 py-2 font-medium">Action</th>
                <th className="px-3 py-2 font-medium">Target</th>
                <th className="px-3 py-2 font-medium">Reason</th>
              </tr>
            </thead>
            <tbody className="divide-y">
              {rows.map((row) => (
                <tr
                  key={row.ID}
                  tabIndex={0}
                  className="cursor-pointer hover:bg-muted/40 focus:bg-muted/40 focus:outline-none"
                  onClick={() => setSelected(row)}
                  onKeyDown={(event) => {
                    if (event.key === "Enter" || event.key === " ") {
                      event.preventDefault();
                      setSelected(row);
                    }
                  }}
                >
                  <td className="px-3 py-2.5 text-xs text-muted-foreground">
                    {formatDateTime(row.OccurredAt)}
                  </td>
                  <td className="px-3 py-2.5">
                    <Badge variant="secondary">{auditActorLabel(row)}</Badge>
                  </td>
                  <td className="px-3 py-2.5">
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px]">
                      {row.Action}
                    </code>
                  </td>
                  <td className="px-3 py-2.5 text-xs text-muted-foreground">
                    {auditTargetLabel(row)}
                  </td>
                  <td className="max-w-sm px-3 py-2.5 text-xs text-muted-foreground">
                    <span className="line-clamp-2">{row.Reason || "—"}</span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <div className="flex items-center justify-between text-xs text-muted-foreground">
        <span>
          Page {page} of {totalPages} · {total} rows
        </span>
        <div className="flex gap-2">
          <Button
            variant="outline"
            size="sm"
            disabled={page <= 1 || loading}
            onClick={() => void load(page - 1)}
          >
            Previous
          </Button>
          <Button
            variant="outline"
            size="sm"
            disabled={page >= totalPages || loading}
            onClick={() => void load(page + 1)}
          >
            Next
          </Button>
        </div>
      </div>

      <Dialog
        open={Boolean(selected)}
        onOpenChange={(open) => !open && setSelected(null)}
      >
        <DialogContent className="max-w-5xl">
          <DialogHeader>
            <DialogTitle>{selected?.Action ?? "Audit event"}</DialogTitle>
            <DialogDescription>
              {selected
                ? `${auditActorLabel(selected)} · ${auditTargetLabel(selected)} · ${formatDateTime(selected.OccurredAt)}`
                : ""}
            </DialogDescription>
          </DialogHeader>
          {selected && (
            <div className="grid gap-3 md:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-xs text-muted-foreground">Before</Label>
                <pre className="max-h-[55vh] overflow-auto rounded-md border bg-muted/30 p-3 text-xs">
                  {formatAuditJson(selected.Before)}
                </pre>
              </div>
              <div className="space-y-1">
                <Label className="text-xs text-muted-foreground">After</Label>
                <pre className="max-h-[55vh] overflow-auto rounded-md border bg-muted/30 p-3 text-xs">
                  {formatAuditJson(selected.After)}
                </pre>
              </div>
            </div>
          )}
        </DialogContent>
      </Dialog>
    </section>
  );
}

// People tab

function PeopleTab() {
  const [query, setQuery] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [users, setUsers] = useState<UserProfile[]>([]);
  const [highlightedIndex, setHighlightedIndex] = useState(0);
  const [selectedUser, setSelectedUser] = useState<UserProfile | null>(null);
  const [assignments, setAssignments] = useState<RBACAssignment[]>([]);
  const [effectivePermissions, setEffectivePermissions] = useState<
    RBACEffectivePermission[]
  >([]);
  const [searchLoading, setSearchLoading] = useState(false);
  const [detailLoading, setDetailLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const handle = window.setTimeout(() => {
      setDebouncedQuery(query.trim());
    }, 300);
    return () => window.clearTimeout(handle);
  }, [query]);

  useEffect(() => {
    if (debouncedQuery.length < 2) {
      setUsers([]);
      setHighlightedIndex(0);
      return;
    }

    let cancelled = false;
    setSearchLoading(true);
    userManagementService
      .listUsers({ search: debouncedQuery, limit: 10, offset: 0 })
      .then((res) => {
        if (cancelled) return;
        setUsers(res.data ?? []);
        setHighlightedIndex(0);
      })
      .catch((e) => {
        if (cancelled) return;
        setError(e instanceof Error ? e.message : "Failed to search users");
      })
      .finally(() => {
        if (!cancelled) setSearchLoading(false);
      });

    return () => {
      cancelled = true;
    };
  }, [debouncedQuery]);

  const loadUserAccess = async (user: UserProfile) => {
    const id = Number(user.id);
    if (!Number.isFinite(id) || id <= 0) {
      setError("Selected user does not have a numeric ID");
      return;
    }
    setDetailLoading(true);
    setError(null);
    try {
      const [nextAssignments, nextPermissions] = await Promise.all([
        rbacService.listPrincipalAssignments("user", id),
        rbacService.listPrincipalEffectivePermissions("user", id),
      ]);
      setAssignments(nextAssignments);
      setEffectivePermissions(nextPermissions);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to load access");
    } finally {
      setDetailLoading(false);
    }
  };

  const selectUser = (user: UserProfile) => {
    setSelectedUser(user);
    setQuery(formatUserDisplayName(user, Number(user.id)));
    setUsers([]);
    void loadUserAccess(user);
  };

  const onSearchKeyDown = (event: React.KeyboardEvent<HTMLInputElement>) => {
    if (users.length === 0) return;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      setHighlightedIndex((idx) => Math.min(idx + 1, users.length - 1));
      return;
    }
    if (event.key === "ArrowUp") {
      event.preventDefault();
      setHighlightedIndex((idx) => Math.max(idx - 1, 0));
      return;
    }
    if (event.key === "Enter") {
      event.preventDefault();
      selectUser(users[highlightedIndex]);
    }
  };

  const assignmentGroups = useMemo(
    () => groupBy(assignments, assignmentScopeKey),
    [assignments],
  );
  const permissionGroups = useMemo(
    () => groupBy(effectivePermissions, effectivePermissionScopeKey),
    [effectivePermissions],
  );

  return (
    <section className="grid gap-4 lg:grid-cols-[320px_minmax(0,1fr)]">
      <div className="space-y-3">
        <Card className="gap-3 py-4">
          <CardHeader className="px-4 [.border-b]:pb-3">
            <CardTitle className="text-sm">People</CardTitle>
            <CardDescription>
              Search by name, email, or username.
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-3 px-4">
            <div className="relative">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                onKeyDown={onSearchKeyDown}
                placeholder="Search people"
                className="pl-8"
                aria-activedescendant={
                  users[highlightedIndex]
                    ? `rbac-person-${users[highlightedIndex].id}`
                    : undefined
                }
                aria-controls="rbac-people-results"
                aria-expanded={users.length > 0}
                role="combobox"
              />
            </div>

            {searchLoading ? (
              <LoadingBlock compact />
            ) : (
              <div
                id="rbac-people-results"
                role="listbox"
                className="max-h-72 space-y-1 overflow-auto"
              >
                {users.map((user, idx) => {
                  const id = Number(user.id);
                  return (
                    <button
                      key={user.id}
                      id={`rbac-person-${user.id}`}
                      type="button"
                      role="option"
                      aria-selected={idx === highlightedIndex}
                      className={cn(
                        "w-full rounded border px-2.5 py-2 text-left text-sm hover:bg-muted",
                        idx === highlightedIndex && "border-primary bg-muted",
                      )}
                      onMouseEnter={() => setHighlightedIndex(idx)}
                      onClick={() => selectUser(user)}
                    >
                      <span className="block font-medium">
                        {formatUserDisplayName(user, id)}
                      </span>
                      <span className="block truncate text-xs text-muted-foreground">
                        {user.email || user.username || `User #${user.id}`}
                      </span>
                    </button>
                  );
                })}
                {debouncedQuery.length >= 2 && users.length === 0 && (
                  <EmptyState
                    compact
                    icon={Search}
                    title="No people found"
                    message="Check the name, email, or username and search again."
                  />
                )}
              </div>
            )}
          </CardContent>
        </Card>

        {selectedUser && (
          <Card className="gap-3 py-4">
            <CardHeader className="px-4 [.border-b]:pb-3">
              <CardTitle className="flex items-center gap-2 text-sm">
                <UserRound className="size-4" />
                {formatUserDisplayName(selectedUser, Number(selectedUser.id))}
              </CardTitle>
              <CardDescription className="truncate">
                {selectedUser.email || selectedUser.username || `User #${selectedUser.id}`}
              </CardDescription>
            </CardHeader>
            <CardContent className="px-4">
              <Button
                variant="outline"
                size="sm"
                onClick={() => void loadUserAccess(selectedUser)}
                disabled={detailLoading}
              >
                <RefreshCw
                  className={cn(
                    "mr-1.5 size-3.5",
                    detailLoading && "animate-spin",
                  )}
                />
                Refresh
              </Button>
            </CardContent>
          </Card>
        )}
      </div>

      <div className="min-w-0 space-y-4">
        {error && <ErrorBanner message={error} />}

        {!selectedUser ? (
          <EmptyState
            icon={UserRound}
            title="Select a person to review access"
            message="Search for a user to inspect direct assignments and effective permissions."
          />
        ) : detailLoading ? (
          <LoadingBlock />
        ) : (
          <>
            <section className="space-y-3">
              <div className="flex items-center justify-between">
                <h2 className="text-sm font-semibold">Assignments</h2>
                <Badge variant="outline">{assignments.length}</Badge>
              </div>
              {assignments.length === 0 ? (
                <EmptyState
                  icon={CheckCircle2}
                  title="No direct assignments"
                  message="This user does not have direct RBAC role assignments."
                  compact
                />
              ) : (
                <div className="space-y-3">
                  {[...assignmentGroups.entries()].map(([scopeKey, list]) => (
                    <div key={scopeKey} className="overflow-hidden rounded-lg border">
                      <div className="flex items-center gap-2 bg-muted/40 px-3 py-2 text-sm font-medium">
                        <ScopeBadge scope={list[0].ScopeKind} />
                        <span>{assignmentScopeLabel(list[0])}</span>
                        <span className="text-xs text-muted-foreground">
                          {list.length} assignment{list.length === 1 ? "" : "s"}
                        </span>
                      </div>
                      <div className="divide-y">
                        {list.map((assignment) => (
                          <div
                            key={assignment.ID}
                            className="flex flex-wrap items-center gap-3 px-3 py-2.5"
                          >
                            <Badge>{assignment.RoleName}</Badge>
                            <span className="text-xs text-muted-foreground">
                              granted {formatDateTime(assignment.GrantedAt)}
                            </span>
                            <Button
                              variant="ghost"
                              size="sm"
                              className="ml-auto h-7 text-destructive hover:text-destructive"
                              onClick={async () => {
                                if (!window.confirm("Revoke this assignment?")) {
                                  return;
                                }
                                try {
                                  await rbacService.revoke(assignment.ID, {
                                    principal_kind: assignment.PrincipalKind,
                                    principal_id: assignment.PrincipalID,
                                  });
                                  await loadUserAccess(selectedUser);
                                } catch (e) {
                                  setError(
                                    e instanceof Error
                                      ? e.message
                                      : "Failed to revoke",
                                  );
                                }
                              }}
                            >
                              <Trash2 className="mr-1 size-3.5" /> Revoke
                            </Button>
                          </div>
                        ))}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </section>

            <Card className="gap-3 py-4">
              <CardHeader className="px-4 [.border-b]:pb-3">
                <CardTitle className="flex items-center justify-between text-sm">
                  <span>Effective Permissions</span>
                  <Badge variant="outline">{effectivePermissions.length}</Badge>
                </CardTitle>
                <CardDescription>Direct role permissions only.</CardDescription>
              </CardHeader>
              <CardContent className="max-h-96 overflow-auto px-4">
                {effectivePermissions.length === 0 ? (
                  <EmptyState
                    compact
                    icon={Shield}
                    title="No direct permissions"
                    message="This user has no direct effective permissions from RBAC assignments."
                  />
                ) : (
                  <div className="space-y-4">
                    {[...permissionGroups.entries()].map(([scopeKey, list]) => (
                      <div key={scopeKey}>
                        <div className="mb-1.5 flex items-center gap-2">
                          <ScopeBadge scope={list[0].ScopeKind} />
                          <span className="text-xs font-medium">
                            {effectivePermissionScopeLabel(list[0])}
                          </span>
                        </div>
                        <div className="space-y-1">
                          {list.map((permission) => (
                            <div
                              key={`${permission.AssignmentID}:${permission.PermissionID}`}
                              className="rounded border border-border/60 bg-muted/20 px-2.5 py-1.5"
                            >
                              <code className="font-mono text-[11px]">
                                {permission.PermissionName}
                              </code>
                              <div className="mt-0.5 flex flex-wrap gap-1.5 text-[10px] text-muted-foreground">
                                <span>{permission.Resource}</span>
                                <span>·</span>
                                <span>{permission.Action}</span>
                                <span>·</span>
                                <span>{permission.RoleName}</span>
                              </div>
                            </div>
                          ))}
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </CardContent>
            </Card>
          </>
        )}
      </div>
    </section>
  );
}

function PrincipalCell({
  assignment,
  users,
}: {
  assignment: RBACAssignment;
  users: Map<number, PrincipalUserInfo>;
}) {
  if (assignment.PrincipalKind === "api_key") {
    // TODO: resolve API-key labels when the backend exposes a listing endpoint.
    return (
      <span className="font-mono text-xs">API key #{assignment.PrincipalID}</span>
    );
  }

  const user = users.get(assignment.PrincipalID);
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 flex-wrap items-baseline gap-x-1.5 gap-y-1">
        <span className="font-medium">
          {user?.displayName ?? `User #${assignment.PrincipalID}`}
        </span>
        {user?.email && (
          <span className="text-xs text-muted-foreground">{user.email}</span>
        )}
      </div>
      <span className="font-mono text-[10px] text-muted-foreground">
        user #{assignment.PrincipalID}
      </span>
    </div>
  );
}

function formatUserDisplayName(user: UserProfile, id: number) {
  const fullName = [user.first_name, user.last_name].filter(Boolean).join(" ");
  return (
    fullName ||
    user.name ||
    user.username ||
    user.email ||
    `User #${id}`
  );
}

function assignmentScopeKey(assignment: RBACAssignment) {
  return `${assignment.ScopeKind}:${assignment.ScopeID ?? ""}`;
}

function effectivePermissionScopeKey(permission: RBACEffectivePermission) {
  return `${permission.ScopeKind}:${permission.ScopeID ?? ""}`;
}

function assignmentScopeLabel(assignment: RBACAssignment) {
  return scopeLabel(assignment.ScopeKind, assignment.ScopeID);
}

function effectivePermissionScopeLabel(permission: RBACEffectivePermission) {
  return scopeLabel(permission.ScopeKind, permission.ScopeID);
}

function scopeLabel(scope: ScopeKind, scopeID?: number | null) {
  if (scope === "platform") return SCOPE_LABEL.platform;
  return `${SCOPE_LABEL[scope]} #${scopeID ?? "unknown"}`;
}

function formatDateTime(value?: string | null) {
  if (!value) return "unknown";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "unknown";
  return date.toLocaleString();
}

function auditActorFilter(
  actorKind: "all" | "user" | "api_key" | "system",
  actorID: string,
) {
  if (actorKind === "all") return undefined;
  if (actorKind === "system") return "system";
  const id = actorID.trim();
  return id ? `${actorKind}:${id}` : actorKind;
}

function auditDateParam(value: string, endOfDay: boolean) {
  if (!value) return undefined;
  return `${value}T${endOfDay ? "23:59:59.999" : "00:00:00.000"}Z`;
}

function auditActorLabel(row: RBACAuditEntry) {
  return row.ActorID ? `${row.ActorKind} #${row.ActorID}` : row.ActorKind;
}

function auditTargetLabel(row: RBACAuditEntry) {
  return `${row.TargetKind} #${row.TargetID}`;
}

function formatAuditJson(value: unknown) {
  if (value == null) return "null";
  return JSON.stringify(value, null, 2);
}

function auditRowsToCsv(rows: RBACAuditEntry[]) {
  const headers = ["Occurred", "Actor", "Action", "Target", "Reason"];
  const lines = rows.map((row) =>
    [
      formatDateTime(row.OccurredAt),
      auditActorLabel(row),
      row.Action,
      auditTargetLabel(row),
      row.Reason ?? "",
    ]
      .map(csvCell)
      .join(","),
  );
  return [headers.map(csvCell).join(","), ...lines].join("\n");
}

function csvCell(value: string) {
  return `"${value.replace(/"/g, '""')}"`;
}

type PrincipalOption = {
  id: number;
  label: string;
  secondary?: string;
  picture?: string;
  hint?: string;
};

function userToPrincipalOption(u: UserProfile): PrincipalOption | null {
  const id = parseInt(u.id, 10);
  if (!Number.isFinite(id) || id <= 0) return null;
  const label = u.name || u.username || u.email || `User #${u.id}`;
  const secondary = u.email && u.email !== label ? u.email : undefined;
  return { id, label, secondary, picture: u.picture };
}

function apiKeyToPrincipalOption(k: ApiKey): PrincipalOption | null {
  const id = parseInt(k.id, 10);
  if (!Number.isFinite(id) || id <= 0) return null;
  const prefix = k.prefix ?? "";
  const suffix = k.suffix ?? "";
  const secondary = prefix || suffix ? `${prefix}…${suffix}` : undefined;
  return { id, label: k.name, secondary, hint: k.is_system ? "System" : undefined };
}

function PrincipalCommandItem({
  option,
  kind,
  selected,
  onSelect,
}: {
  option: PrincipalOption;
  kind: "user" | "api_key";
  selected: boolean;
  onSelect: () => void;
}) {
  const Icon = kind === "user" ? UserRound : Lock;
  return (
    <CommandItem
      value={`${option.id} ${option.label} ${option.secondary ?? ""}`}
      onSelect={onSelect}
      className="gap-2"
    >
      <Check
        className={cn("size-4", selected ? "opacity-100" : "opacity-0")}
      />
      {option.picture ? (
        <img
          src={option.picture}
          alt=""
          className="size-6 shrink-0 rounded-full object-cover"
        />
      ) : (
        <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-muted">
          <Icon className="size-3.5" />
        </span>
      )}
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <span className="truncate">{option.label}</span>
          {option.hint && (
            <Badge variant="secondary" className="text-[10px]">
              {option.hint}
            </Badge>
          )}
        </div>
        {option.secondary && (
          <div className="truncate text-xs text-muted-foreground">
            {option.secondary}
          </div>
        )}
      </div>
    </CommandItem>
  );
}

function PrincipalPicker({
  principalKind,
  value,
  onChange,
}: {
  principalKind: "user" | "api_key";
  value: PrincipalOption | null;
  onChange: (option: PrincipalOption | null) => void;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [results, setResults] = useState<PrincipalOption[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const reqRef = useRef(0);

  useEffect(() => {
    const t = setTimeout(() => setDebouncedQuery(query.trim()), 200);
    return () => clearTimeout(t);
  }, [query]);

  useEffect(() => {
    if (!open) return;
    const my = ++reqRef.current;
    setLoading(true);
    setError(null);
    (async () => {
      try {
        if (principalKind === "user") {
          const res = await userManagementService.listUsers({
            search: debouncedQuery || undefined,
            limit: 20,
          });
          if (my !== reqRef.current) return;
          const opts = (res.data ?? [])
            .map(userToPrincipalOption)
            .filter((o): o is PrincipalOption => o !== null);
          setResults(opts);
        } else {
          const res = await apiKeyService.listApiKeys();
          if (my !== reqRef.current) return;
          const q = debouncedQuery.toLowerCase();
          const opts = (res.items ?? [])
            .filter((k: ApiKey) => k.status !== "revoked")
            .filter(
              (k: ApiKey) =>
                !q ||
                k.name.toLowerCase().includes(q) ||
                (k.prefix ?? "").toLowerCase().includes(q),
            )
            .map(apiKeyToPrincipalOption)
            .filter((o: PrincipalOption | null): o is PrincipalOption => o !== null);
          setResults(opts);
        }
      } catch (e) {
        if (my !== reqRef.current) return;
        setError(e instanceof Error ? e.message : "Failed to load");
        setResults([]);
      } finally {
        if (my === reqRef.current) setLoading(false);
      }
    })();
  }, [open, principalKind, debouncedQuery]);

  const triggerIcon = principalKind === "user" ? UserRound : Lock;
  const TriggerIcon = triggerIcon;

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="outline"
          role="combobox"
          aria-expanded={open}
          className="h-9 w-full justify-between px-3 font-normal"
        >
          <span className="flex min-w-0 items-center gap-2">
            <TriggerIcon className="size-4 shrink-0 opacity-60" />
            {value ? (
              <span className="flex min-w-0 items-center gap-1.5">
                <span className="truncate">{value.label}</span>
                {value.secondary && (
                  <span className="truncate text-xs text-muted-foreground">
                    · {value.secondary}
                  </span>
                )}
              </span>
            ) : (
              <span className="text-muted-foreground">
                {principalKind === "user"
                  ? "Search by name or email…"
                  : "Pick an API key…"}
              </span>
            )}
          </span>
          <ChevronDown className="ml-2 size-4 shrink-0 opacity-60" />
        </Button>
      </PopoverTrigger>
      <PopoverContent
        className="w-[var(--radix-popover-trigger-width)] p-0"
        align="start"
      >
        <Command shouldFilter={false}>
          <CommandInput
            value={query}
            onValueChange={setQuery}
            placeholder={
              principalKind === "user"
                ? "Search users by name or email…"
                : "Filter API keys…"
            }
          />
          <CommandList>
            {loading && results.length === 0 && (
              <div className="flex items-center justify-center py-6">
                <Loader2 className="size-4 animate-spin opacity-60" />
              </div>
            )}
            {!loading && results.length === 0 && (
                <CommandEmpty>
                  {error ??
                    (debouncedQuery
                      ? `No ${principalKind === "user" ? "users" : "API keys"} match.`
                      : principalKind === "user"
                        ? "Type to search users."
                        : "No API keys available.")}
                </CommandEmpty>
              )}
            {results.length > 0 && (
              <CommandGroup
                heading={principalKind === "user" ? "Users" : "API keys"}
              >
                {results.map((opt) => (
                  <PrincipalCommandItem
                    key={`res-${opt.id}`}
                    option={opt}
                    kind={principalKind}
                    selected={value?.id === opt.id}
                    onSelect={() => {
                      onChange(opt);
                      setOpen(false);
                    }}
                  />
                ))}
              </CommandGroup>
            )}
          </CommandList>
        </Command>
      </PopoverContent>
    </Popover>
  );
}

function AssignmentEditor({
  defaultScope,
  defaultScopeID,
  onClose,
  onSaved,
}: {
  defaultScope: ScopeKind;
  defaultScopeID: number | null;
  onClose: () => void;
  onSaved: () => void | Promise<void>;
}) {
  const [principalKind, setPrincipalKind] = useState<"user" | "api_key">("user");
  const [principal, setPrincipal] = useState<PrincipalOption | null>(null);
  const [roles, setRoles] = useState<RBACRole[]>([]);
  const [roleID, setRoleID] = useState<string>("");
  const [expiresAt, setExpiresAt] = useState("");
  const [reason, setReason] = useState("");
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [overrideAcknowledged, setOverrideAcknowledged] = useState(false);

  const showOverrideWarning =
    isOverrideScope(defaultScope) && !overrideAcknowledged;
  useEffect(() => {
    rbacService
      .listRoles({ scope_kind: defaultScope })
      .then(setRoles)
      .catch((e) =>
        setError(e instanceof Error ? e.message : "Failed to load roles"),
      );
  }, [defaultScope]);

  // Different principal kinds use disjoint id namespaces — clear when the
  // user toggles so a stale users.id doesn't get submitted as an api_key id.
  useEffect(() => {
    setPrincipal(null);
  }, [principalKind]);

  const submit = async () => {
    setError(null);
    setSaving(true);
    try {
      if (!principal) throw new Error("Pick a principal");
      const rid = parseInt(roleID, 10);
      if (!Number.isFinite(rid)) throw new Error("Pick a role");
      const trimmedReason = reason.trim();
      await rbacService.assign({
        principal_kind: principalKind,
        principal_id: principal.id,
        role_id: rid,
        scope_kind: defaultScope,
        scope_id: defaultScopeID,
        expires_at: expiresAt ? new Date(expiresAt).toISOString() : undefined,
        reason: trimmedReason || undefined,
      });
      await onSaved();
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to assign");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>
            Grant role at {SCOPE_LABEL[defaultScope]}
            {defaultScopeID != null ? ` #${defaultScopeID}` : ""}
          </DialogTitle>
          <DialogDescription>
            The principal will gain every permission bundled into the chosen
            role at this scope.
          </DialogDescription>
        </DialogHeader>

        {error && <ErrorBanner message={error} />}

        {showOverrideWarning && (
          <div className="space-y-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-sm text-amber-900 dark:text-amber-100">
            <div className="flex items-start gap-2">
              <AlertCircle className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-300" />
              <div className="space-y-1">
                <p className="font-semibold">
                  {RBAC_COPY.grantDialog.overrideWarningTitle}
                </p>
                <p className="text-xs leading-relaxed">
                  {RBAC_COPY.grantDialog.overrideWarningBody(
                    SCOPE_LABEL[defaultScope],
                  )}
                </p>
              </div>
            </div>
            <div className="flex flex-wrap gap-2 pl-6">
              <Button
                size="sm"
                variant="outline"
                onClick={() => setOverrideAcknowledged(true)}
              >
                {RBAC_COPY.grantDialog.continueOverride}
              </Button>
            </div>
          </div>
        )}

        <div className="grid gap-3">
          <Field label="Principal kind">
            <Select
              value={principalKind}
              onValueChange={(v) => setPrincipalKind(v as "user" | "api_key")}
            >
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="user">User</SelectItem>
                <SelectItem value="api_key">API key</SelectItem>
              </SelectContent>
            </Select>
          </Field>
          <Field label="Principal">
            <PrincipalPicker
              principalKind={principalKind}
              value={principal}
              onChange={setPrincipal}
            />
          </Field>
          <Field label="Role">
            <Select value={roleID} onValueChange={setRoleID}>
              <SelectTrigger>
                <SelectValue placeholder="— pick a role —" />
              </SelectTrigger>
              <SelectContent>
                {roles.map((r) => (
                  <SelectItem key={r.ID} value={String(r.ID)}>
                    {r.DisplayName}{" "}
                    <span className="text-muted-foreground">({r.Name})</span>
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Field>
          <Collapsible open={showAdvanced} onOpenChange={setShowAdvanced}>
            <CollapsibleTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-7 w-fit gap-1 px-2 text-xs text-muted-foreground"
              >
                <ChevronDown
                  className={cn(
                    "size-3 transition-transform",
                    showAdvanced && "rotate-180",
                  )}
                />
                Advanced
              </Button>
            </CollapsibleTrigger>
            <CollapsibleContent className="grid gap-3 pt-2">
              <Field label="Expires at">
                <Input
                  type="datetime-local"
                  value={expiresAt}
                  onChange={(e) => setExpiresAt(e.target.value)}
                />
              </Field>
              <Field label="Reason">
                <Textarea
                  value={reason}
                  maxLength={500}
                  onChange={(e) => setReason(e.target.value)}
                  placeholder="Optional context"
                  className="min-h-20"
                />
              </Field>
            </CollapsibleContent>
          </Collapsible>
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={saving}>
            Cancel
          </Button>
          <Button
            onClick={submit}
            disabled={saving || !principal || !roleID}
          >
            {saving ? (
              <>
                <Loader2 className="mr-1.5 size-4 animate-spin" /> Granting…
              </>
            ) : (
              "Grant"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}


