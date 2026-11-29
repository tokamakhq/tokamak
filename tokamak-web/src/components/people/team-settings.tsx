import { useMemo, useState } from "react";
import { Link, useLocation, useNavigate, useParams } from "@tanstack/react-router";
import { ArrowLeft, Loader2 } from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Button,
  Input,
  Label,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Textarea,
  toast,
} from "@tokamak/ui";
import { EmptyState, ErrorBanner, formatInt } from "@tokamak/analytics";
import { organizationRoleLabels } from "@/components/admin/people-model";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { MAX_TEAM_DEPTH, buildTeamTree, childrenOf, depthOf, kindOf, pathOf } from "@/lib/team-tree";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { organizationTeamsService, type OrgTeam, type OrgTeamKind } from "@/services/admin-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useLoaded, useTeamKinds, useTeamRoster, useTeamsDirectory } from "./people-data";
import { errorText } from "./team-membership";
import { KindCards, MoveTeamDialog, TeamKindBadge, TeamPath } from "./team-structure";

// Team settings: rename, retype, move, ownership, archive,
// delete — and the organization's own team kinds, since a kind is a row an
// administrator can add, not a constant.
//
// Every write here needs org.admin (the route guard); the copy says what each
// action changes so the reader is not left to infer it: renaming changes the
// path, retyping changes a badge, moving changes what totals a team counts
// toward, archiving hides, deleting removes roles and refuses attributed keys.
export function TeamSettingsPage() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return <ScopedTeamSettings key={`${userId}:${orgId}`} />;
}

function ScopedTeamSettings() {
  const params = useParams({ strict: false }) as { teamId?: string };
  const teamId = Number(params.teamId);
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const authority = useOrgUsageAuthority(org?.id);
  const canManage = authority.rbacReady && authority.canAdminister;

  const teams = useTeamsDirectory(org?.id);
  const kinds = useTeamKinds(org?.id);
  const tree = useMemo(() => buildTeamTree(teams.data ?? []), [teams.data]);
  const team = useMemo(() => teams.data?.find((t) => t.internal_id === teamId), [teams.data, teamId]);
  const roster = useTeamRoster(Number.isFinite(teamId) && teamId > 0 ? teamId : null, org?.id);
  const children = useMemo(() => (team ? childrenOf(tree, team.internal_id) : []), [tree, team]);
  const backSearch = tidySearch({ ...(search.range ? { range: search.range } : {}), ...(search.start ? { start: search.start } : {}), ...(search.end ? { end: search.end } : {}), ...(search.expanded ? { expanded: search.expanded } : {}) });

  // Structure
  const [moving, setMoving] = useState(false);
  async function makeTopLevel() {
    if (!team || team.parent_id === null) return;
    try {
      await organizationTeamsService.move(team.internal_id, null);
      toast.success(`${team.name} is now top-level`);
      teams.reload();
    } catch (e) {
      toast.error(errorText(e));
    }
  }

  // Ownership
  const [newOwner, setNewOwner] = useState("");
  const [transferring, setTransferring] = useState(false);
  const owner = roster.data?.find((m) => m.user_id === team?.owner_id);
  async function transfer() {
    if (!team || !newOwner || transferring) return;
    setTransferring(true);
    try {
      await organizationTeamsService.transferOwnership(team.internal_id, Number(newOwner));
      const who = roster.data?.find((m) => m.user_id === Number(newOwner));
      toast.success(`${who?.name || who?.email || "The new owner"} now owns ${team.name}`);
      setNewOwner("");
      teams.reload();
      roster.reload();
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setTransferring(false);
    }
  }

  // Danger zone
  const impactLoad = useLoaded(() => organizationTeamsService.deleteImpact(teamId), [teamId, team?.children_count, team?.member_count], Boolean(team));
  const impact = impactLoad.data;
  const impactError = impactLoad.error;
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [confirmArchive, setConfirmArchive] = useState(false);
  const [destroying, setDestroying] = useState(false);
  async function archive() {
    if (!team) return;
    setDestroying(true);
    try {
      await organizationTeamsService.archive(team.internal_id);
      toast.success(`${team.name} archived`);
      void navigate({ to: "/people/teams", search: backSearch });
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setDestroying(false);
      setConfirmArchive(false);
    }
  }
  async function remove() {
    if (!team) return;
    setDestroying(true);
    try {
      await organizationTeamsService.remove(team.internal_id);
      toast.success(`${team.name} deleted`);
      void navigate({ to: "/people/teams", search: backSearch });
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setDestroying(false);
      setConfirmDelete(false);
    }
  }

  const kind = team ? kindOf(team, kinds.data ?? []) : null;
  const parent = team?.parent_id != null ? tree.byId.get(team.parent_id) : undefined;
  const depth = team ? depthOf(tree, team.internal_id) : 0;

  return (
    <div className="min-w-0 space-y-6">
      <Button variant="link" size="sm" asChild className="px-0">
        {team ? (
          <Link to="/people/teams/$teamId" params={{ teamId: String(team.internal_id) }} search={backSearch}><ArrowLeft className="size-4" aria-hidden />Back to {team.name}</Link>
        ) : (
          <Link to="/people/teams" search={backSearch}><ArrowLeft className="size-4" aria-hidden />Back to teams</Link>
        )}
      </Button>
      {teams.error ? <ErrorBanner message="Teams could not be loaded." onRetry={teams.reload} /> : null}
      {teams.data && !team ? <EmptyState title="Team unavailable" description="This team is not in the active organization, or it was removed." /> : null}
      {authority.rbacReady && !canManage ? <p role="alert" className="text-sm">Team settings are available to organization administrators.</p> : null}
      {team && canManage ? (
        <>
          <PageHeader
            as="h1"
            title={(
              <span className="inline-flex flex-wrap items-center gap-2">
                {team.name} settings
                <TeamKindBadge kind={kind} className="text-xs" />
              </span>
            )}
            description={<>Structure changes need <span className="font-medium">org.admin</span>. Renaming, retyping and moving never touch usage history or API keys — a key stays attributed to the same team id.</>}
          />
          <div className="grid gap-6 2xl:grid-cols-[minmax(0,1fr)_26rem]">
            <div className="min-w-0 space-y-6">
              <GeneralForm key={`${team.internal_id}:${team.name}:${team.description}:${team.kind_id}`} team={team} parentName={parent?.name} childCount={children.length} kinds={kinds.data ?? []} onSaved={teams.reload} />

              <section aria-label="Place in structure" className="space-y-3 rounded-xl border border-border bg-card p-4">
                <div className="flex flex-wrap items-baseline justify-between gap-2">
                  <h2 className="font-semibold">Place in structure</h2>
                  <span className="text-xs text-muted-foreground">Depth {depth + 1} of {MAX_TEAM_DEPTH}</span>
                </div>
                <dl className="grid gap-2 text-sm sm:grid-cols-[10rem_1fr]">
                  <dt className="text-muted-foreground">Current parent</dt>
                  <dd className="flex flex-wrap items-center gap-2">{parent ? <><TeamPath names={pathOf(tree, parent.internal_id)} orgName={org?.name} /><TeamKindBadge kind={kindOf(parent, kinds.data ?? [])} /></> : <span>{org?.name ?? "Organization"} · top level</span>}</dd>
                  <dt className="text-muted-foreground">Sub-teams</dt>
                  <dd>{children.length ? children.map((c) => c.name).join(", ") : "None"}</dd>
                  <dt className="text-muted-foreground">Roll-up</dt>
                  <dd>{parent ? `${team.name}'s totals count toward ${parent.name}.` : `${team.name} counts toward the organization total only.`}{children.length ? ` Its sub-teams count toward ${team.name}.` : ""}</dd>
                </dl>
                <div className="flex flex-wrap items-center gap-2">
                  <Button variant="outline" size="sm" onClick={() => setMoving(true)}>Move to another parent…</Button>
                  <Button variant="outline" size="sm" disabled={team.parent_id === null} onClick={() => void makeTopLevel()}>Make top-level</Button>
                  <span className="text-xs text-muted-foreground">Moving a node moves its whole subtree. A node cannot be moved under one of its own sub-teams.</span>
                </div>
                {org && moving ? <MoveTeamDialog open onOpenChange={(o) => { if (!o) setMoving(false); }} tree={tree} kinds={kinds.data ?? []} team={team} orgName={org.name} onMoved={() => teams.reload()} /> : null}
              </section>

              <section aria-label="Ownership" className="space-y-3 rounded-xl border border-border bg-card p-4">
                <h2 className="font-semibold">Ownership</h2>
                <dl className="grid gap-2 text-sm sm:grid-cols-[10rem_1fr]">
                  <dt className="text-muted-foreground">Owner</dt>
                  <dd className="flex flex-wrap items-center gap-2">
                    <span>{owner ? owner.name || owner.email : team.owner_id === null ? "Nobody (orphaned — the owner's account was deleted)" : `User ${team.owner_id}`}</span>
                    {owner?.name && owner.email ? <span className="text-xs text-muted-foreground">{owner.email}</span> : null}
                  </dd>
                  <dt className="text-muted-foreground">Transfer to</dt>
                  <dd className="flex flex-wrap items-center gap-2">
                    <Select value={newOwner} onValueChange={setNewOwner} disabled={transferring || !roster.data}>
                      <SelectTrigger className="h-8 min-w-56" aria-label="New owner"><SelectValue placeholder="A current member" /></SelectTrigger>
                      <SelectContent className="max-h-64">
                        {(roster.data ?? []).filter((m) => m.user_id !== team.owner_id).map((m) => (
                          <SelectItem key={m.user_id} value={String(m.user_id)}>{m.name || m.email || `User ${m.user_id}`} · {organizationRoleLabels[m.role] ?? m.role}</SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                    <Button size="sm" variant="outline" disabled={!newOwner || transferring} onClick={() => { if (globalThis.confirm(`Transfer ownership of ${team.name}? The current owner becomes an admin.`)) void transfer(); }}>
                      {transferring ? <Loader2 className="size-4 animate-spin" aria-hidden /> : null}Transfer ownership
                    </Button>
                  </dd>
                </dl>
                <p className="text-xs text-muted-foreground">Every team keeps exactly one owner. Parents do not own their sub-teams; a department head is a direct member with the Admin or Owner role on the department.</p>
              </section>

              <TeamKindsSection kinds={kinds.data ?? []} loading={kinds.loading} onChanged={kinds.reload} />
            </div>

            <div className="min-w-0 space-y-6">
              <section aria-label="Danger zone" className="space-y-4 rounded-xl border border-destructive/30 bg-destructive/5 p-4">
                <h2 className="font-semibold text-destructive">Danger zone</h2>
                <div className="space-y-2 text-sm">
                  <p className="font-medium">Archive {team.name}</p>
                  <p className="text-xs text-muted-foreground">Hides the team and releases its name. Keys attributed to it keep working and its history stays. Reversible from the API.{children.length ? ` Blocked while it has sub-teams (${children.map((c) => c.name).join(", ")}).` : ""}</p>
                  <Button variant="outline" size="sm" disabled={children.length > 0 || destroying} onClick={() => setConfirmArchive(true)}>Archive…</Button>
                </div>
                <hr className="border-destructive/20" />
                <div className="space-y-2 text-sm">
                  <p className="font-medium">Delete {team.name}</p>
                  {impactError ? <p className="text-xs text-destructive">{impactError}</p> : null}
                  {impact ? (
                    <ul className="list-disc space-y-0.5 pl-4 text-xs text-muted-foreground">
                      {impact.blocked ? <li className="text-destructive">Blocked: move or delete {impact.children.map((c) => c.name).join(", ")} first.</li> : null}
                      <li>{formatInt(impact.direct_members)} direct {impact.direct_members === 1 ? "member loses their" : "members lose their"} team role{impact.descendant_members !== impact.direct_members ? ` (${formatInt(impact.descendant_members)} people across the subtree)` : ""}.</li>
                      <li>API keys attributed to {team.name} stop working (403 default_team_unavailable) until they are reissued. Core cannot count them here.</li>
                      <li>Usage history keeps the team id and is not deleted.</li>
                    </ul>
                  ) : !impactError ? <p className="text-xs text-muted-foreground">Checking what deletion touches…</p> : null}
                  <Button variant="destructive" size="sm" disabled={!impact || impact.blocked || destroying} onClick={() => setConfirmDelete(true)}>Delete…{impact?.blocked ? ` (${impact.children.length} sub-team${impact.children.length === 1 ? "" : "s"})` : ""}</Button>
                </div>
              </section>
              <section aria-label="What changes when" className="rounded-xl border border-border bg-card p-4 text-xs">
                <h2 className="mb-2 text-sm font-semibold">What changes when</h2>
                <dl className="grid gap-1.5 sm:grid-cols-[6rem_1fr]">
                  <dt className="text-muted-foreground">Rename</dt><dd>Path slug, CLI name, breadcrumbs</dd>
                  <dt className="text-muted-foreground">Retype</dt><dd>Badge and grouping level in Insights, nothing else</dd>
                  <dt className="text-muted-foreground">Move</dt><dd>Which totals it counts toward, from the next request on; history is re-read, not rewritten</dd>
                  <dt className="text-muted-foreground">Archive</dt><dd>Hidden from pickers and the tree; keys keep working</dd>
                  <dt className="text-muted-foreground">Delete</dt><dd>Roster and RBAC grants purged; attributed keys refused</dd>
                </dl>
              </section>
            </div>
          </div>

          <AlertDialog open={confirmArchive} onOpenChange={setConfirmArchive}>
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>Archive {team.name}?</AlertDialogTitle>
                <AlertDialogDescription>The team is hidden and its name is released. Keys attributed to it keep working; nothing about its usage history changes.</AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel disabled={destroying}>Cancel</AlertDialogCancel>
                <AlertDialogAction disabled={destroying} onClick={(e) => { e.preventDefault(); void archive(); }}>Archive</AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
          <AlertDialog open={confirmDelete} onOpenChange={setConfirmDelete}>
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>Delete {team.name}?</AlertDialogTitle>
                <AlertDialogDescription>
                  {formatInt(impact?.direct_members ?? team.member_count)} {(impact?.direct_members ?? team.member_count) === 1 ? "member loses their" : "members lose their"} team role. API keys attributed to this team stop working until they are reissued. Usage history keeps the team id. This cannot be undone.
                </AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel disabled={destroying}>Cancel</AlertDialogCancel>
                <AlertDialogAction disabled={destroying} className="bg-destructive text-white hover:bg-destructive/90" onClick={(e) => { e.preventDefault(); void remove(); }}>Delete team</AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        </>
      ) : null}
    </div>
  );
}

/**
 * Name, description and kind. Keyed by the team's current values from the
 * page, so a save that lands re-mounts it with the fresh row instead of an
 * effect copying props into state.
 */
function GeneralForm({ team, parentName, childCount, kinds, onSaved }: { team: OrgTeam; parentName?: string; childCount: number; kinds: OrgTeamKind[]; onSaved: () => void }) {
  const [name, setName] = useState(team.name);
  const [description, setDescription] = useState(team.description);
  const [kindId, setKindId] = useState<number | null>(team.kind_id);
  const [saving, setSaving] = useState(false);
  const dirty = name.trim() !== team.name || description.trim() !== team.description || kindId !== team.kind_id;
  async function save() {
    if (!dirty || saving) return;
    setSaving(true);
    try {
      await organizationTeamsService.update(team.internal_id, {
        ...(name.trim() !== team.name ? { name: name.trim() } : {}),
        ...(description.trim() !== team.description ? { description: description.trim() } : {}),
        ...(kindId && kindId !== team.kind_id ? { kind_id: kindId } : {}),
      });
      toast.success(`${name.trim()} saved`);
      onSaved();
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setSaving(false);
    }
  }
  return (
    <section aria-label="General" className="space-y-4 rounded-xl border border-border bg-card p-4">
      <h2 className="font-semibold">General</h2>
      <div className="space-y-1.5">
        <Label htmlFor="team-name">Name</Label>
        <Input id="team-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />
        <p className="text-xs text-muted-foreground">Unique among {parentName ? `the children of ${parentName}` : "top-level teams"}. Slug <code className="rounded bg-muted px-1 font-mono">{team.slug}</code> · path <code className="rounded bg-muted px-1 font-mono">{team.path_slug || team.slug}</code>.</p>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="team-description">Description</Label>
        <Textarea id="team-description" value={description} onChange={(e) => setDescription(e.target.value)} rows={2} maxLength={2000} placeholder="What this group is responsible for" />
      </div>
      <div className="space-y-2">
        <Label>Type</Label>
        <KindCards kinds={kinds} value={kindId} onChange={setKindId} name="team-kind" />
        <p className="rounded-md border border-blue-200 bg-blue-50 p-3 text-xs text-blue-900 dark:border-blue-900 dark:bg-blue-950 dark:text-blue-100">
          Type is a label. Changing it keeps {team.name}&apos;s {childCount} {childCount === 1 ? "sub-team" : "sub-teams"}, its {formatInt(team.descendant_member_count)} people and every budget. Only the badge and the grouping level in Insights change.
        </p>
      </div>
      <div className="flex justify-end gap-2">
        <Button variant="outline" size="sm" disabled={!dirty || saving} onClick={() => { setName(team.name); setDescription(team.description); setKindId(team.kind_id); }}>Discard</Button>
        <Button size="sm" disabled={!dirty || saving || !name.trim()} onClick={() => void save()}>
          {saving ? <Loader2 className="size-4 animate-spin" aria-hidden /> : null}Save changes
        </Button>
      </div>
    </section>
  );
}

/** The organization's team kinds: the system three plus its own labels. */
function TeamKindsSection({ kinds, loading, onChanged }: { kinds: OrgTeamKind[]; loading: boolean; onChanged: () => void }) {
  const [key, setKey] = useState("");
  const [label, setLabel] = useState("");
  const [description, setDescription] = useState("");
  const [pending, setPending] = useState(false);
  const keyOk = /^[a-z][a-z0-9_]{0,39}$/.test(key.trim().toLowerCase());
  async function add() {
    if (!keyOk || !label.trim() || pending) return;
    setPending(true);
    try {
      await organizationTeamsService.createKind({ key: key.trim().toLowerCase(), label: label.trim(), description: description.trim() });
      toast.success(`Kind ${label.trim()} added`);
      setKey("");
      setLabel("");
      setDescription("");
      onChanged();
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setPending(false);
    }
  }
  async function archiveKind(k: OrgTeamKind) {
    if (!globalThis.confirm(`Retire the ${k.label} kind? Teams still using it must be relabelled first.`)) return;
    try {
      await organizationTeamsService.archiveKind(k.id);
      toast.success(`${k.label} retired`);
      onChanged();
    } catch (e) {
      toast.error(errorText(e));
    }
  }
  return (
    <section aria-label="Team kinds" className="space-y-3 rounded-xl border border-border bg-card p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="font-semibold">Team kinds</h2>
        <span className="text-xs text-muted-foreground">Labels a team can carry · system kinds are read-only</span>
      </div>
      {loading && kinds.length === 0 ? <p className="text-sm text-muted-foreground">Loading…</p> : null}
      <ul className="divide-y divide-border">
        {kinds.map((k) => (
          <li key={k.id} className="flex flex-wrap items-center justify-between gap-2 py-2 text-sm">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <TeamKindBadge kind={k} />
              <code className="rounded bg-muted px-1 font-mono text-xs">{k.key}</code>
              {k.description ? <span className="text-xs text-muted-foreground">{k.description}</span> : null}
            </div>
            {k.system ? <span className="text-xs text-muted-foreground">system</span> : <Button variant="ghost" size="sm" onClick={() => void archiveKind(k)}>Retire</Button>}
          </li>
        ))}
      </ul>
      <form
        className="grid gap-2 sm:grid-cols-[10rem_12rem_1fr_auto]"
        onSubmit={(e) => {
          e.preventDefault();
          void add();
        }}
      >
        <Input value={key} onChange={(e) => setKey(e.target.value)} placeholder="key (e.g. squad)" aria-label="Kind key" aria-invalid={Boolean(key) && !keyOk} maxLength={40} />
        <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="Label" aria-label="Kind label" maxLength={80} />
        <Input value={description} onChange={(e) => setDescription(e.target.value)} placeholder="Description (optional)" aria-label="Kind description" />
        <Button type="submit" size="sm" disabled={!keyOk || !label.trim() || pending}>{pending ? <Loader2 className="size-4 animate-spin" aria-hidden /> : null}Add kind</Button>
      </form>
      <p className="text-xs text-muted-foreground">Keys are lowercase letters, digits and underscores. A kind used by a live team cannot be retired.</p>
    </section>
  );
}
