import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Archive,
  ArchiveRestore,
  Building2,
  Crown,
  KeyRound,
  MoreHorizontal,
  Pencil,
  Plus,
  Search,
  UserCog,
  UserPlus,
} from "lucide-react";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Empty,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
  Input,
  Label,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  Skeleton,
  StatCard,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  toast,
} from "@tokamak/ui";

import { ScopedUsageDashboard } from "@/components/admin/usage-limits/scoped-usage-dashboard";
import { ClaudePoolPanel } from "@/components/admin/claude-pool-panel";
import { ByokPanel } from "@/components/admin/byok-panel";
import { CapturePanel } from "@/components/admin/capture-panel";
import { GuardrailsPanel } from "@/components/admin/guardrails-panel";
import { OrganizationTeams } from "@/components/admin/organization-teams";
import {
  modelCatalogService,
  platformOrganizationsService,
  type OrganizationTemplate,
  type PlatformOrganization,
} from "@/services/admin-service";
import { platformOrgUsageService } from "@/services/usage-limits-service";
import { useAuth } from "@/stores/auth-store";

// Per-org feature catalog, mirroring the backend
// (services/core/internal/domain/organization/features.go). The always-on
// surfaces (Model API, API keys, usage) are intentionally absent. The backend
// resolves every known key to its default — on — before it answers, so the
// checkbox reads the resolved value and an organization narrows what it wants
// narrowed by storing an explicit false. `defaultEnabled: false` marks an
// opt-in feature, so a key an older backend does not report yet reads as off.
const FEATURE_LABELS: Array<{ key: string; label: string; hint: string; defaultEnabled?: boolean }> = [
  { key: "analytics", label: "Analytics", hint: "Usage charts and the activity page in the customer app." },
  {
    key: "member_usage_transparency",
    label: "Member usage transparency",
    hint: "Lets every member of this organization open the organization-wide Analytics view, including each colleague's spend and the usage export. On by default — clear it to restrict the view to administrators, who keep it either way.",
  },
  {
    key: "insights",
    label: "Insights",
    hint: "Coding-tool sessions, the live view and activity heat maps, for this organization's owners and admins only. Off by default; the server refuses the Insights routes the moment it is switched off.",
  },
  {
    key: "insights_prompt_summaries",
    label: "Insights prompt summaries",
    hint: "Lets Insights say what people worked on: tokamak launch exports each prompt's text, the server summarises it (per session, per person, per organization) and discards the prompt. Off by default and independent of Insights; while off, the launcher exports no prompt text and the server drops it if a client sends it. Needs a summary model: the organization's internal model, or the deployment default.",
  },
  {
    key: "byok",
    label: "Bring your own key",
    hint: "Lets this organization's owners and admins add their own Anthropic or OpenAI keys; requests those keys serve are metered at the org's internal price and never charged to its wallet. Off by default; the server refuses every BYOK route while it is off. Fee, fallback and allowed kinds live on the BYOK tab.",
    defaultEnabled: false,
  },
  {
    key: "data_capture",
    label: "Data capture",
    hint: "Records every inference request and its reassembled response (messages, tool calls, thinking, usage, tags) for this organization, into the platform bucket or the organization's own S3. Off by default; switching on starts in metadata only, and the organization's admins choose full capture, retention and the destination. Members see a recording notice at tokamak launch. Mode and counts live on the Data capture tab.",
    defaultEnabled: false,
  },
  {
    key: "usage_reports",
    label: "Monthly usage reports",
    hint: "Lets this organization's owners and admins generate and download its monthly usage report (cost, teams, models, members, reliability and, with Insights on, coding sessions) from Organization › Settings › Reports, as a printable page or CSV files, and have last month's report generated on the 1st. Off by default; the server refuses the report routes while it is off.",
    defaultEnabled: false,
  },
  {
    key: "guardrails",
    label: "Guardrails",
    hint: "Organization admins can create content policies that flag, mask, cloak or block PII and secrets. Off by default; while off, requests are forwarded unchanged.",
    defaultEnabled: false,
  },
];

function featureEnabled(o: PlatformOrganization, key: string): boolean {
  const stored = o.enabled_features?.[key];
  if (stored !== undefined) return stored;
  return FEATURE_LABELS.find((f) => f.key === key)?.defaultEnabled ?? true;
}

export type OrganizationSheetTab = "features" | "usage" | "teams" | "claude-pool" | "byok" | "capture" | "guardrails";

function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

type Dialogs =
  | { kind: "rename"; org: PlatformOrganization }
  | { kind: "admin"; org: PlatformOrganization }
  | { kind: "owner"; org: PlatformOrganization }
  | null;

// OrganizationAdmin is the console's home: every tenant on the platform, one
// row each, with the row's actions in a menu and everything that used to open
// inline (features, Claude Pool, owner, usage) in a side panel. The table stays
// scannable at any number of organizations; the panel is where you work on one.
//
// `initialOrgId` / `initialTab` deep-link into the panel (/organizations?org=
// 12&tab=byok, used by the BYOK overview); `onSheetClose` lets the route drop
// that link so a reload does not reopen a panel the operator closed.
export function OrganizationAdmin({
  initialOrgId,
  initialTab,
  onSheetClose,
}: {
  initialOrgId?: number;
  initialTab?: OrganizationSheetTab;
  onSheetClose?: () => void;
} = {}) {
  const [orgs, setOrgs] = useState<PlatformOrganization[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [busyId, setBusyId] = useState<number | "create" | null>(null);
  const [query, setQuery] = useState("");
  const [showArchived, setShowArchived] = useState(false);

  const [createOpen, setCreateOpen] = useState(false);
  const [dialog, setDialog] = useState<Dialogs>(null);
  const [inspectId, setInspectIdState] = useState<number | null>(initialOrgId ?? null);
  const [sheetTab, setSheetTab] = useState<OrganizationSheetTab>(initialTab ?? "features");
  const setInspectId = (id: number | null) => {
    setInspectIdState(id);
    if (id != null) setSheetTab("features");
    else onSheetClose?.();
  };
  const [catalogs, setCatalogs] = useState<ModelCatalog[]>([]);
  const [impersonated, setImpersonated] = useState<{ orgID: number; orgName: string } | null>(null);

  const startImpersonation = useAuth((s) => s.startImpersonation);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await platformOrganizationsService.list(true);
      setOrgs(res.data ?? []);
    } catch (e) {
      setError(errText(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    let active = true;
    (async () => {
      try {
        const res = await platformOrganizationsService.list(true);
        if (active) setOrgs(res.data ?? []);
      } catch (e) {
        if (active) setError(errText(e));
      } finally {
        if (active) setLoading(false);
      }
    })();
    return () => {
      active = false;
    };
  }, []);

  // The catalog only feeds the internal-model picker in an organization's
  // sheet, so it is read the first time a sheet opens, not on every visit to
  // the list.
  const wantsCatalogs = inspectId != null;
  const catalogsRequested = useRef(false);
  useEffect(() => {
    if (!wantsCatalogs || catalogsRequested.current) return;
    catalogsRequested.current = true;
    void modelCatalogService
      .listModelCatalogs({ active: true, limit: 200 })
      .then((res) => setCatalogs(res.data ?? []))
      .catch(() => setCatalogs([]));
  }, [wantsCatalogs]);

  const run = async (id: number | "create", fn: () => Promise<unknown>, ok?: string) => {
    setBusyId(id);
    setError(null);
    try {
      await fn();
      if (ok) toast.success(ok);
      await load();
      return true;
    } catch (e) {
      toast.error(errText(e));
      return false;
    } finally {
      setBusyId(null);
    }
  };

  const impersonateOwner = async (o: PlatformOrganization) => {
    if (
      !confirm(
        `Impersonate the owner of "${o.name}"? You will act as that user — and be recorded as doing so — until you stop impersonating.`,
      )
    ) {
      return;
    }
    setBusyId(o.id);
    try {
      const session = await platformOrganizationsService.impersonateOwner(o.id);
      startImpersonation(
        { access_token: session.access_token, refresh_token: session.refresh_token },
        { id: session.user.id, email: session.user.email, name: session.user.name, picture: session.user.picture },
      );
      // No active-organization switch here, unlike the customer app: every
      // route this console ships is platform scope. Report which organization
      // the session was opened against — the server resolves it from the org's
      // recorded owner, so it is the same value the audit row carries.
      setImpersonated({ orgID: session.organization_id ?? o.id, orgName: o.name });
    } catch (e) {
      toast.error(errText(e));
    } finally {
      setBusyId(null);
    }
  };

  const toggleArchive = (o: PlatformOrganization) =>
    run(
      o.id,
      () => (o.archived ? platformOrganizationsService.unarchive(o.id) : platformOrganizationsService.archive(o.id)),
      o.archived ? `“${o.name}” unarchived` : `“${o.name}” archived`,
    );

  const toggleFeature = (o: PlatformOrganization, key: string, enabled: boolean) =>
    run(
      o.id,
      () => platformOrganizationsService.updateFeatures(o.id, { [key]: enabled }),
      `${enabled ? "Enabled" : "Disabled"} ${key} for “${o.name}”`,
    );

  const saveInternalModel = (o: PlatformOrganization, model: string) =>
    run(
      o.id,
      () => platformOrganizationsService.updateInternalModel(o.id, model),
      model ? `Internal model set for “${o.name}”` : `Internal model reset to default for “${o.name}”`,
    );

  const visible = useMemo(() => {
    const q = query.trim().toLowerCase();
    return orgs.filter((o) => {
      if (!showArchived && o.archived) return false;
      if (!q) return true;
      return o.name.toLowerCase().includes(q) || o.slug.toLowerCase().includes(q) || o.public_id.toLowerCase().includes(q);
    });
  }, [orgs, query, showArchived]);

  const inspected = inspectId == null ? null : (orgs.find((o) => o.id === inspectId) ?? null);
  const counts = useMemo(
    () => ({
      total: orgs.length,
      active: orgs.filter((o) => !o.archived).length,
      orphaned: orgs.filter((o) => !o.archived && !o.owner_id).length,
      archived: orgs.filter((o) => o.archived).length,
    }),
    [orgs],
  );

  return (
    <>
      <PageHeader
        as="h1"
        title="Organizations"
        description="Every tenant on the platform. Members, roles and settings belong to each organization's own admins — to act inside one, impersonate its owner."
        actions={
          <Button onClick={() => setCreateOpen(true)} className="gap-2">
            <Plus />
            New organization
          </Button>
        }
      />

      <div className="grid gap-4 sm:grid-cols-4">
        <StatCard label="Organizations" value={counts.total} icon={<Building2 />} tone="primary" loading={loading} />
        <StatCard label="Active" value={counts.active} loading={loading} />
        <StatCard
          label="Without owner"
          value={counts.orphaned}
          hint={counts.orphaned > 0 ? "Nobody can administer these" : "All owned"}
          tone={counts.orphaned > 0 ? "warning" : "default"}
          loading={loading}
        />
        <StatCard label="Archived" value={counts.archived} loading={loading} />
      </div>

      {error && (
        <Alert variant="destructive">
          <AlertTitle>Could not load organizations</AlertTitle>
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      )}
      {impersonated && (
        <Alert>
          <AlertTitle>Acting as the owner of {impersonated.orgName}</AlertTitle>
          <AlertDescription>
            Organization {impersonated.orgID}. You are recorded as doing so. Organization administration lives in the
            customer app — this console only manages the platform.
          </AlertDescription>
        </Alert>
      )}

      <div className="flex flex-wrap items-center gap-3">
        <div className="relative w-full max-w-sm">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Search by name, slug or id"
            className="pl-8"
            aria-label="Search organizations"
          />
        </div>
        <Label className="flex items-center gap-2 text-sm font-normal text-muted-foreground">
          <Switch checked={showArchived} onCheckedChange={setShowArchived} aria-label="Show archived organizations" />
          Show archived
        </Label>
        <span className="ml-auto text-sm text-muted-foreground tabular-nums">
          {visible.length} of {orgs.length}
        </span>
      </div>

      <div className="overflow-hidden rounded-lg border border-border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Organization</TableHead>
              <TableHead>Slug</TableHead>
              <TableHead>Owner</TableHead>
              <TableHead>Status</TableHead>
              <TableHead className="w-12 text-right">
                <span className="sr-only">Actions</span>
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading &&
              Array.from({ length: 4 }, (_, i) => (
                <TableRow key={`s-${i}`}>
                  <TableCell>
                    <Skeleton className="h-4 w-40" />
                  </TableCell>
                  <TableCell>
                    <Skeleton className="h-4 w-24" />
                  </TableCell>
                  <TableCell>
                    <Skeleton className="h-4 w-16" />
                  </TableCell>
                  <TableCell>
                    <Skeleton className="h-5 w-14 rounded-full" />
                  </TableCell>
                  <TableCell />
                </TableRow>
              ))}
            {!loading &&
              visible.map((o) => {
                const busy = busyId === o.id;
                return (
                  <TableRow
                    key={o.id}
                    className="cursor-pointer"
                    onClick={() => setInspectId(o.id)}
                    data-state={inspectId === o.id ? "selected" : undefined}
                  >
                    <TableCell>
                      <span className="font-medium">{o.name}</span>
                      <span className="block font-mono text-xs text-muted-foreground">{o.public_id}</span>
                    </TableCell>
                    <TableCell className="text-muted-foreground">{o.slug}</TableCell>
                    <TableCell>
                      {o.owner_id ? (
                        <span className="text-muted-foreground tabular-nums">user {o.owner_id}</span>
                      ) : (
                        <Badge variant="outline" className="border-warning/50 text-warning">
                          No owner
                        </Badge>
                      )}
                    </TableCell>
                    <TableCell>
                      {o.is_default ? (
                        <Badge variant="secondary">Default</Badge>
                      ) : o.archived ? (
                        <Badge variant="outline">Archived</Badge>
                      ) : (
                        <Badge variant="outline" className="border-success/50 text-success">
                          Active
                        </Badge>
                      )}
                    </TableCell>
                    <TableCell className="text-right" onClick={(e) => e.stopPropagation()}>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button variant="ghost" size="icon-sm" disabled={busy} aria-label={`Actions for ${o.name}`}>
                            <MoreHorizontal />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end" className="min-w-52">
                          <DropdownMenuLabel className="truncate">{o.name}</DropdownMenuLabel>
                          <DropdownMenuSeparator />
                          <DropdownMenuItem className="gap-2" onClick={() => setInspectId(o.id)}>
                            <UserCog />
                            Open
                          </DropdownMenuItem>
                          <DropdownMenuItem className="gap-2" onClick={() => setDialog({ kind: "rename", org: o })}>
                            <Pencil />
                            Rename
                          </DropdownMenuItem>
                          <DropdownMenuItem className="gap-2" onClick={() => setDialog({ kind: "admin", org: o })}>
                            <UserPlus />
                            Add admin
                          </DropdownMenuItem>
                          <DropdownMenuItem className="gap-2" onClick={() => setDialog({ kind: "owner", org: o })}>
                            <Crown />
                            {o.owner_id ? "Transfer ownership" : "Assign owner"}
                          </DropdownMenuItem>
                          {!o.archived && (
                            <DropdownMenuItem
                              className="gap-2"
                              disabled={!o.owner_id}
                              onClick={() => void impersonateOwner(o)}
                              title={o.owner_id ? undefined : "Assign an owner first"}
                            >
                              <KeyRound />
                              Impersonate owner
                            </DropdownMenuItem>
                          )}
                          {!o.is_default && (
                            <>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem className="gap-2" onClick={() => void toggleArchive(o)}>
                                {o.archived ? <ArchiveRestore /> : <Archive />}
                                {o.archived ? "Unarchive" : "Archive"}
                              </DropdownMenuItem>
                            </>
                          )}
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </TableCell>
                  </TableRow>
                );
              })}
            {!loading && visible.length === 0 && (
              <TableRow>
                <TableCell colSpan={5} className="p-0">
                  <Empty className="border-0">
                    <EmptyHeader>
                      <EmptyMedia variant="icon">
                        <Building2 />
                      </EmptyMedia>
                      <EmptyTitle>{orgs.length === 0 ? "No organizations yet" : "Nothing matches"}</EmptyTitle>
                      <EmptyDescription>
                        {orgs.length === 0
                          ? "Create the first organization and assign its owner."
                          : "Try another search, or show archived organizations."}
                      </EmptyDescription>
                    </EmptyHeader>
                  </Empty>
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>

      <CreateOrganizationDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        busy={busyId === "create"}
        onCreate={async (name, template, owner) => {
          const ok = await run(
            "create",
            () => platformOrganizationsService.create(name, template, owner),
            `Created “${name}”`,
          );
          if (ok) setCreateOpen(false);
        }}
      />

      <RowDialogs
        key={dialog ? `${dialog.kind}-${dialog.org.id}` : "closed"}
        dialog={dialog}
        busy={dialog ? busyId === dialog.org.id : false}
        onClose={() => setDialog(null)}
        onRename={async (o, name) => {
          if (await run(o.id, () => platformOrganizationsService.updateName(o.id, name), "Name updated")) setDialog(null);
        }}
        onAddAdmin={async (o, email) => {
          if (await run(o.id, () => platformOrganizationsService.addAdmin(o.id, email), `Added ${email} as admin`))
            setDialog(null);
        }}
        onSetOwner={async (o, email) => {
          if (await run(o.id, () => platformOrganizationsService.setOwner(o.id, email), `Owner of “${o.name}” is now ${email}`))
            setDialog(null);
        }}
      />

      <Sheet open={inspected != null} onOpenChange={(open) => !open && setInspectId(null)}>
        <SheetContent className="w-full overflow-y-auto sm:max-w-2xl">
          {inspected && (
            <>
              <SheetHeader>
                <SheetTitle className="flex items-center gap-2">
                  {inspected.name}
                  {inspected.is_default && <Badge variant="secondary">Default</Badge>}
                  {inspected.archived && <Badge variant="outline">Archived</Badge>}
                </SheetTitle>
                <SheetDescription className="font-mono text-xs">
                  {inspected.public_id} · {inspected.slug}
                </SheetDescription>
              </SheetHeader>
              <Tabs
                value={sheetTab}
                onValueChange={(v) => setSheetTab(v as OrganizationSheetTab)}
                className="mt-4 min-w-0 px-4 pb-6"
              >
                <TabsList className="flex h-auto w-full flex-wrap justify-start">
                  <TabsTrigger value="features">Features</TabsTrigger>
                  <TabsTrigger value="usage">Usage</TabsTrigger>
                  <TabsTrigger value="teams">Teams</TabsTrigger>
                  <TabsTrigger value="claude-pool">Claude Pool</TabsTrigger>
                  <TabsTrigger value="byok">BYOK</TabsTrigger>
                  <TabsTrigger value="capture">Data capture</TabsTrigger>
                  <TabsTrigger value="guardrails">Guardrails</TabsTrigger>
                </TabsList>
                <TabsContent value="features" className="space-y-6 pt-4">
                  <section className="space-y-3">
                    <div>
                      <h3 className="text-sm font-semibold">Enabled features</h3>
                      <p className="text-xs text-muted-foreground">Model API, API keys and usage are always on.</p>
                    </div>
                    {FEATURE_LABELS.map(({ key, label, hint }) => {
                      const enabled = featureEnabled(inspected, key);
                      return (
                        <div key={key} className="flex items-start justify-between gap-4 rounded-md border border-border p-3">
                          <div>
                            <Label htmlFor={`feature-${key}`} className="text-sm">
                              {label}
                            </Label>
                            <p className="text-xs text-muted-foreground">{hint}</p>
                          </div>
                          <Switch
                            id={`feature-${key}`}
                            checked={enabled}
                            disabled={busyId === inspected.id}
                            onCheckedChange={(v) => void toggleFeature(inspected, key, v)}
                          />
                        </div>
                      );
                    })}
                  </section>
                  <section className="space-y-2">
                    <div>
                      <h3 className="text-sm font-semibold">Internal model</h3>
                      <p className="text-xs text-muted-foreground">
                        Used for server-side calls such as CLI session summaries. Empty means the platform default.
                      </p>
                    </div>
                    <Select
                      value={inspected.internal_model || "__default__"}
                      onValueChange={(v) => void saveInternalModel(inspected, v === "__default__" ? "" : v)}
                      disabled={busyId === inspected.id}
                    >
                      <SelectTrigger aria-label={`Internal model for ${inspected.name}`} className="w-full">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="__default__">Platform default</SelectItem>
                        {catalogs.map((m) => (
                          <SelectItem key={m.public_id} value={m.public_id}>
                            {m.model_display_name || m.public_id}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </section>
                </TabsContent>
                <TabsContent value="usage" className="pt-4">
                  <ScopedUsageDashboard usage={platformOrgUsageService(inspected.id)} />
                </TabsContent>
                <TabsContent value="teams" className="pt-4">
                  <OrganizationTeams organizationId={inspected.id} />
                </TabsContent>
                <TabsContent value="claude-pool" className="pt-4">
                  <ClaudePoolPanel org={inspected} />
                </TabsContent>
                <TabsContent value="byok" className="pt-4">
                  <ByokPanel
                    org={inspected}
                    enabled={featureEnabled(inspected, "byok")}
                    busy={busyId === inspected.id}
                    onToggleEnabled={(v) => void toggleFeature(inspected, "byok", v)}
                  />
                </TabsContent>
                <TabsContent value="capture" className="pt-4">
                  <CapturePanel
                    org={inspected}
                    enabled={featureEnabled(inspected, "data_capture")}
                    busy={busyId === inspected.id}
                    onToggleEnabled={(v) => void toggleFeature(inspected, "data_capture", v)}
                  />
                </TabsContent>
                <TabsContent value="guardrails" className="pt-4">
                  <GuardrailsPanel
                    org={inspected}
                    enabled={featureEnabled(inspected, "guardrails")}
                    busy={busyId === inspected.id}
                    onToggleEnabled={(v) => void toggleFeature(inspected, "guardrails", v)}
                  />
                </TabsContent>
              </Tabs>
            </>
          )}
        </SheetContent>
      </Sheet>
    </>
  );
}

function CreateOrganizationDialog({
  open,
  onOpenChange,
  busy,
  onCreate,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  busy: boolean;
  onCreate: (name: string, template: OrganizationTemplate, ownerEmail: string) => Promise<void>;
}) {
  const [name, setName] = useState("");
  const [owner, setOwner] = useState("");
  const [template, setTemplate] = useState<OrganizationTemplate>("full_workspace");
  const canSubmit = name.trim() !== "" && owner.trim() !== "" && !busy;

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => {
        onOpenChange(o);
        if (!o) {
          setName("");
          setOwner("");
          setTemplate("full_workspace");
        }
      }}
    >
      <DialogContent className="sm:max-w-md">
        <form
          onSubmit={(e) => {
            e.preventDefault();
            if (canSubmit) void onCreate(name.trim(), template, owner.trim());
          }}
          className="space-y-4"
        >
          <DialogHeader>
            <DialogTitle>New organization</DialogTitle>
            <DialogDescription>
              An organization needs an owner from day one: one with no owner is one nobody can administer.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="org-name">Name</Label>
            <Input id="org-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="Acme Inc." autoFocus />
          </div>
          <div className="space-y-2">
            <Label htmlFor="org-owner">Owner email</Label>
            <Input
              id="org-owner"
              type="email"
              value={owner}
              onChange={(e) => setOwner(e.target.value)}
              placeholder="owner@example.com"
              required
            />
          </div>
          <div className="space-y-2">
            <Label>Template</Label>
            <Select value={template} onValueChange={(v) => setTemplate(v as OrganizationTemplate)}>
              <SelectTrigger className="w-full" aria-label="Organization template">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="full_workspace">Full workspace — all features</SelectItem>
                <SelectItem value="api_only">API only — model API, keys, usage</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" disabled={!canSubmit}>
              {busy ? "Creating…" : "Create"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function RowDialogs({
  dialog,
  busy,
  onClose,
  onRename,
  onAddAdmin,
  onSetOwner,
}: {
  dialog: Dialogs;
  busy: boolean;
  onClose: () => void;
  onRename: (o: PlatformOrganization, name: string) => Promise<void>;
  onAddAdmin: (o: PlatformOrganization, email: string) => Promise<void>;
  onSetOwner: (o: PlatformOrganization, email: string) => Promise<void>;
}) {
  const org = dialog?.org;
  // The parent keys this component on (kind, org), so a different dialog mounts
  // fresh and the initial value is the right one without an effect.
  const [value, setValue] = useState(dialog?.kind === "rename" && org ? org.name : "");

  if (!dialog || !org) return null;

  const copy = {
    rename: {
      title: `Rename “${org.name}”`,
      description: "The slug and public id stay the same.",
      label: "Name",
      type: "text",
      placeholder: "Organization name",
      cta: "Save",
    },
    admin: {
      title: `Add an admin to “${org.name}”`,
      description: "The person must already have an account. They get the admin role in this organization.",
      label: "Email",
      type: "email",
      placeholder: "admin@example.com",
      cta: "Add admin",
    },
    owner: {
      title: org.owner_id ? `Transfer ownership of “${org.name}”` : `Assign an owner to “${org.name}”`,
      description: org.owner_id
        ? "The current owner keeps their membership as an admin."
        : "This organization has no owner. Nobody can administer it until you assign one.",
      label: "Owner email",
      type: "email",
      placeholder: "owner@example.com",
      cta: org.owner_id ? "Transfer" : "Assign",
    },
  }[dialog.kind];

  const submit = () => {
    const v = value.trim();
    if (!v) return;
    if (dialog.kind === "rename") void onRename(org, v);
    else if (dialog.kind === "admin") void onAddAdmin(org, v);
    else void onSetOwner(org, v);
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="sm:max-w-md">
        <form
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
          className="space-y-4"
        >
          <DialogHeader>
            <DialogTitle>{copy.title}</DialogTitle>
            <DialogDescription>{copy.description}</DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="row-dialog-field">{copy.label}</Label>
            <Input
              id="row-dialog-field"
              type={copy.type}
              value={value}
              onChange={(e) => setValue(e.target.value)}
              placeholder={copy.placeholder}
              autoFocus
            />
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={busy || !value.trim()}>
              {busy ? "Working…" : copy.cta}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
