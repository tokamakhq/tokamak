import { useMemo, useState } from "react";
import { ChevronRight, Loader2, Search } from "lucide-react";
import {
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Textarea,
  toast,
} from "@tokamak/ui";
import { organizationTeamsService, type OrgTeam, type OrgTeamKind } from "@/services/admin-service";
import {
  type TeamTree,
  canAddChild,
  childrenOf,
  depthOf,
  flattenTree,
  pathOf,
  subtreeIds,
  suggestedKindKey,
  validMoveTargets,
} from "@/lib/team-tree";
import { errorText } from "./team-membership";

// The structure controls of People: the kind badge, the path
// line, the parent picker, and the two dialogs that change where a team sits.
//
// Both dialogs say what a change does and does not do before the button: a
// move changes which totals a team counts toward from the next request on and
// nothing about its keys, members or history; a kind is a label. That is the
// whole reason the dialogs exist rather than an inline select.

/** Colour a kind by its system key; custom kinds get the outline. */
export function TeamKindBadge({ kind, className }: { kind: OrgTeamKind | null | undefined; className?: string }) {
  if (!kind) return null;
  const tone =
    kind.key === "department"
      ? "border-indigo-200 bg-indigo-50 text-indigo-800 dark:border-indigo-900 dark:bg-indigo-950 dark:text-indigo-200"
      : kind.key === "sub_department"
        ? "border-cyan-200 bg-cyan-50 text-cyan-800 dark:border-cyan-900 dark:bg-cyan-950 dark:text-cyan-200"
        : kind.system
          ? "border-border bg-muted text-muted-foreground"
          : "";
  return (
    <Badge variant="outline" className={`${tone} ${className ?? ""}`.trim()} title={kind.description || kind.label}>
      {kind.label}
    </Badge>
  );
}

/** "Acme / Engineering / Platform" with the last segment emphasised. */
export function TeamPath({ names, orgName, className, current = true }: { names: string[]; orgName?: string; className?: string; current?: boolean }) {
  const parts = orgName ? [orgName, ...names] : names;
  return (
    <span className={`inline-flex flex-wrap items-center gap-1 text-xs text-muted-foreground ${className ?? ""}`.trim()}>
      {parts.map((p, i) => (
        <span key={`${i}-${p}`} className="inline-flex items-center gap-1">
          {i > 0 ? <ChevronRight className="size-3 opacity-60" aria-hidden /> : null}
          <span className={current && i === parts.length - 1 ? "font-medium text-foreground" : ""}>{p}</span>
        </span>
      ))}
    </span>
  );
}

/** One line under a team name: direct, total and sub-team counts. */
export function teamCountsLine(team: OrgTeam): string {
  const direct = team.member_count;
  const total = team.descendant_member_count ?? direct;
  const parts: string[] = [];
  if (total !== direct) parts.push(`${direct} direct · ${total} in total`);
  else parts.push(`${direct} ${direct === 1 ? "member" : "members"}`);
  if (team.children_count > 0) parts.push(`${team.children_count} ${team.children_count === 1 ? "sub-team" : "sub-teams"}`);
  return parts.join(" · ");
}

export interface ParentPickerProps {
  tree: TeamTree;
  kinds: OrgTeamKind[];
  value: number | null;
  onChange: (parentId: number | null) => void;
  /** Ids that may be chosen; anything else is shown disabled. Root is always allowed unless rootAllowed is false. */
  allowed: Set<number>;
  rootAllowed?: boolean;
  rootLabel: string;
  disabledReason?: (teamId: number) => string | undefined;
}

/** A searchable, indented list of the organization's teams with the root on top. */
export function ParentPicker({ tree, kinds, value, onChange, allowed, rootAllowed = true, rootLabel, disabledReason }: ParentPickerProps) {
  const [q, setQ] = useState("");
  const rows = useMemo(() => flattenTree(tree, () => true), [tree]);
  const needle = q.trim().toLowerCase();
  const filtered = needle ? rows.filter((r) => pathOf(tree, r.team.internal_id).join(" / ").toLowerCase().includes(needle)) : rows;
  const kindById = useMemo(() => new Map(kinds.map((k) => [k.id, k])), [kinds]);
  return (
    <div className="space-y-2">
      <div className="relative">
        <Search className="pointer-events-none absolute left-2.5 top-2.5 size-4 text-muted-foreground" aria-hidden />
        <Input value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search teams…" className="pl-8" aria-label="Search teams" />
      </div>
      <div role="listbox" aria-label="Parent team" className="max-h-60 overflow-y-auto rounded-md border border-border bg-background text-sm">
        <button
          type="button"
          role="option"
          aria-selected={value === null}
          disabled={!rootAllowed}
          onClick={() => onChange(null)}
          className={`flex w-full items-center gap-2 px-3 py-2 text-left hover:bg-muted disabled:cursor-not-allowed disabled:opacity-50 ${value === null ? "bg-primary/5 shadow-[inset_3px_0_0_var(--color-primary)]" : ""}`}
        >
          <span className="font-medium">{rootLabel}</span>
          <span className="ml-auto text-xs text-muted-foreground">top level</span>
        </button>
        {filtered.map(({ team, depth }) => {
          const ok = allowed.has(team.internal_id);
          const reason = ok ? undefined : disabledReason?.(team.internal_id);
          const kids = childrenOf(tree, team.internal_id).length;
          return (
            <button
              key={team.internal_id}
              type="button"
              role="option"
              aria-selected={value === team.internal_id}
              disabled={!ok}
              title={reason}
              onClick={() => onChange(team.internal_id)}
              style={{ paddingLeft: `${12 + (needle ? 0 : depth) * 18}px` }}
              className={`flex w-full items-center gap-2 border-t border-border/60 py-2 pr-3 text-left hover:bg-muted disabled:cursor-not-allowed disabled:opacity-50 ${value === team.internal_id ? "bg-primary/5 shadow-[inset_3px_0_0_var(--color-primary)]" : ""}`}
            >
              <span className="truncate">{needle ? pathOf(tree, team.internal_id).join(" / ") : team.name}</span>
              <TeamKindBadge kind={team.kind ?? kindById.get(team.kind_id) ?? null} />
              <span className="ml-auto shrink-0 text-xs text-muted-foreground">{reason ?? (kids > 0 ? `${kids} sub-team${kids === 1 ? "" : "s"}` : `${team.member_count} member${team.member_count === 1 ? "" : "s"}`)}</span>
            </button>
          );
        })}
        {filtered.length === 0 ? <p className="p-3 text-xs text-muted-foreground">No team matches.</p> : null}
      </div>
    </div>
  );
}

/** Radio cards for the kinds. */
export function KindCards({ kinds, value, onChange, name }: { kinds: OrgTeamKind[]; value: number | null; onChange: (id: number) => void; name: string }) {
  return (
    <div role="radiogroup" aria-label="Type" className="grid gap-2 sm:grid-cols-3">
      {kinds.map((k) => {
        const on = value === k.id;
        return (
          <label
            key={k.id}
            className={`relative flex cursor-pointer flex-col gap-1 rounded-lg border p-3 text-sm transition-colors hover:bg-muted/60 ${on ? "border-primary bg-primary/5 shadow-[inset_0_0_0_1px_var(--color-primary)]" : "border-border"}`}
          >
            <input type="radio" name={name} className="sr-only" checked={on} onChange={() => onChange(k.id)} />
            <span className="flex items-center justify-between gap-2">
              <TeamKindBadge kind={k} />
              <span aria-hidden className={`size-3.5 rounded-full border ${on ? "border-[5px] border-primary" : "border-muted-foreground/40"}`} />
            </span>
            <span className="text-xs leading-snug text-muted-foreground">{k.description || (k.system ? "" : "Organization-defined label")}</span>
          </label>
        );
      })}
    </div>
  );
}

export interface NewTeamDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  tree: TeamTree;
  kinds: OrgTeamKind[];
  orgName: string;
  /** Pre-selected parent (Add sub-team), or null for the top level. */
  initialParentId?: number | null;
  members: OrganizationMember[];
  currentUserId?: number;
  onCreated: (team: OrgTeam) => void;
}

/** Create a team anywhere in the structure. */
export function NewTeamDialog({ open, onOpenChange, tree, kinds, orgName, initialParentId = null, members, currentUserId, onCreated }: NewTeamDialogProps) {
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [parentId, setParentId] = useState<number | null>(initialParentId);
  const [kindId, setKindId] = useState<number | null>(null);
  const [ownerId, setOwnerId] = useState<string>(currentUserId ? String(currentUserId) : "");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Callers mount this dialog when it opens and unmount it when it closes, so
  // every opening starts from the props above; there is no reset to do.

  const parent = parentId !== null ? tree.byId.get(parentId) : undefined;
  const parentKind = parent ? kinds.find((k) => k.id === parent.kind_id) : undefined;
  const suggested = useMemo(() => kinds.find((k) => k.key === suggestedKindKey(parentKind?.key ?? null)) ?? kinds.find((k) => k.key === "team") ?? kinds[0], [kinds, parentKind?.key]);
  const effectiveKind = kinds.find((k) => k.id === kindId) ?? suggested;
  const allowedParents = useMemo(() => new Set([...tree.byId.keys()].filter((id) => canAddChild(tree, id))), [tree]);
  const slug = name.trim().toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
  const parentPath = parent ? pathOf(tree, parent.internal_id) : [];
  const parentSlug = parent ? parent.path_slug || parent.slug : "";
  const pathSlug = [parentSlug, slug].filter(Boolean).join("/");
  const siblings = parentId === null ? tree.roots : childrenOf(tree, parentId);
  const duplicate = Boolean(slug) && siblings.some((s) => s.slug === slug);
  const valid = Boolean(slug) && !duplicate && Boolean(effectiveKind) && !pending;

  async function submit() {
    if (!valid || !effectiveKind) return;
    setPending(true);
    setError(null);
    try {
      const created = await organizationTeamsService.create(name.trim(), description.trim(), {
        parent_id: parentId,
        kind_id: effectiveKind.id,
        owner_user_id: ownerId ? Number(ownerId) : undefined,
      });
      toast.success(`${created.name} created${parent ? ` under ${parent.name}` : ""}`);
      onCreated(created);
      onOpenChange(false);
    } catch (e) {
      setError(errorText(e));
    } finally {
      setPending(false);
    }
  }

  const owners = useMemo(() => [...members].sort((a, b) => (a.name || a.email || "").localeCompare(b.name || b.email || "")), [members]);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[92vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>New team</DialogTitle>
          <DialogDescription>
            Create a node anywhere in the organization structure. Its type is a label you can change later; its place in the structure decides whose totals it rolls into.
          </DialogDescription>
        </DialogHeader>
        <form
          className="space-y-5"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          <div className="space-y-1.5">
            <Label htmlFor="new-team-name">Name</Label>
            <Input id="new-team-name" value={name} onChange={(e) => setName(e.target.value)} autoFocus maxLength={255} aria-invalid={duplicate} />
            <p className="text-xs text-muted-foreground">
              {duplicate ? (
                <span className="text-destructive">A team with this name already exists {parent ? `under ${parent.name}` : "at the top level"}.</span>
              ) : (
                <>Names must be unique among siblings under the same parent. The same name may exist under a different parent.</>
              )}
            </p>
          </div>
          <div className="space-y-1.5">
            <Label>Type</Label>
            <KindCards kinds={kinds} value={effectiveKind?.id ?? null} onChange={setKindId} name="new-team-kind" />
            <p className="text-xs text-muted-foreground">
              {kindId === null && suggested ? <>Suggested from the parent: <span className="font-medium">{suggested.label}</span>. </> : null}
              Any type is allowed at any level (max depth 5).
            </p>
          </div>
          <div className="space-y-1.5">
            <Label>Parent</Label>
            <ParentPicker
              tree={tree}
              kinds={kinds}
              value={parentId}
              onChange={setParentId}
              allowed={allowedParents}
              rootLabel={orgName}
              disabledReason={() => "already 5 levels deep"}
            />
            <p className="text-xs text-muted-foreground">Choose <span className="font-medium">{orgName}</span> to create a top-level team. Any existing team can be a parent.</p>
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="new-team-owner">Owner</Label>
              <Select value={ownerId} onValueChange={setOwnerId}>
                <SelectTrigger id="new-team-owner" aria-label="Team owner"><SelectValue placeholder="You" /></SelectTrigger>
                <SelectContent className="max-h-64">
                  {owners.map((m) => (
                    <SelectItem key={m.user_id} value={String(m.user_id)}>
                      {m.name || m.email || `User ${m.user_id}`}{m.user_id === currentUserId ? " (you)" : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">Fixed role · transfer later from team settings.</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="new-team-description">Description <span className="text-muted-foreground">(optional)</span></Label>
              <Textarea id="new-team-description" value={description} onChange={(e) => setDescription(e.target.value)} rows={2} maxLength={2000} />
            </div>
          </div>
          <div className="rounded-md border border-dashed border-border bg-muted/30 p-3 text-sm">
            <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Result</p>
            <div className="mt-1 flex flex-wrap items-center gap-2">
              <TeamPath names={[...parentPath, name.trim() || "New team"]} orgName={orgName} />
              <TeamKindBadge kind={effectiveKind} />
            </div>
            <p className="mt-2 text-xs text-muted-foreground">
              {parent ? <>Usage attributed to this team will count in {parentPath.join(", ")}&apos;s totals. </> : <>A top-level team counts toward the organization total only. </>}
              {pathSlug ? <>CLI: <code className="rounded bg-muted px-1 font-mono">tokamak auth-token --team {pathSlug}</code></> : null}
            </p>
          </div>
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)} disabled={pending}>Cancel</Button>
            <Button type="submit" disabled={!valid}>
              {pending ? <Loader2 className="size-4 animate-spin" aria-hidden /> : null}
              Create team
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export interface MoveTeamDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  tree: TeamTree;
  kinds: OrgTeamKind[];
  team: OrgTeam;
  orgName: string;
  onMoved: (team: OrgTeam) => void;
}

/** Re-parent a team and its whole subtree. */
export function MoveTeamDialog({ open, onOpenChange, tree, kinds, team, orgName, onMoved }: MoveTeamDialogProps) {
  const [target, setTarget] = useState<number | null>(team.parent_id ?? null);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const allowed = useMemo(() => validMoveTargets(tree, team.internal_id), [tree, team.internal_id]);
  const excluded = useMemo(() => new Set(subtreeIds(tree, team.internal_id)), [tree, team.internal_id]);
  const before = pathOf(tree, team.internal_id);
  const targetPath = target !== null ? pathOf(tree, target) : [];
  const after = [...targetPath, team.name];
  const unchanged = (target ?? null) === (team.parent_id ?? null);
  const subtree = excluded.size - 1;
  const oldParent = team.parent_id != null ? tree.byId.get(team.parent_id) : undefined;
  const newParent = target !== null ? tree.byId.get(target) : undefined;

  async function submit() {
    if (unchanged || pending) return;
    setPending(true);
    setError(null);
    try {
      const moved = await organizationTeamsService.move(team.internal_id, target);
      toast.success(`${team.name} moved ${newParent ? `under ${newParent.name}` : "to the top level"}`);
      onMoved(moved);
      onOpenChange(false);
    } catch (e) {
      setError(errorText(e));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[92vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Move {team.name}</DialogTitle>
          <DialogDescription>
            Pick the new parent. The whole subtree{subtree > 0 ? ` (${subtree} sub-team${subtree === 1 ? "" : "s"})` : ""} moves with it. A team cannot be moved under itself or one of its own sub-teams, and the structure stays within 5 levels.
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <ParentPicker
            tree={tree}
            kinds={kinds}
            value={target}
            onChange={setTarget}
            allowed={allowed}
            rootLabel={`${orgName} · make ${team.name} top-level`}
            disabledReason={(id) => (id === team.internal_id ? "itself" : excluded.has(id) ? "its own sub-team" : id === team.parent_id ? "current parent" : "too deep")}
          />
          <div className="rounded-md border border-dashed border-border bg-muted/30 p-3 text-sm">
            <div className="flex flex-wrap items-center gap-2">
              <TeamPath names={before} />
              <span className="text-muted-foreground" aria-hidden>→</span>
              <TeamPath names={after} />
            </div>
            <div className="mt-3 grid gap-3 text-xs sm:grid-cols-2">
              <div>
                <p className="font-medium text-foreground">Unchanged</p>
                <ul className="mt-1 list-disc space-y-0.5 pl-4 text-muted-foreground">
                  <li>{team.name}&apos;s members and their roles</li>
                  <li>Every API key attributed to {team.name} (attribution is by team id)</li>
                  <li>All of {team.name}&apos;s usage history and Insights</li>
                  <li>Its own budgets, if any</li>
                </ul>
              </div>
              <div>
                <p className="font-medium text-foreground">Changes from the next request</p>
                <ul className="mt-1 list-disc space-y-0.5 pl-4 text-muted-foreground">
                  <li>
                    {oldParent ? `${oldParent.name}'s total no longer includes ${team.name}` : `${team.name} stops being a top-level team`}
                    {newParent ? `; ${newParent.name}'s total does` : "; it counts toward the organization total only"}
                  </li>
                  <li>Path becomes <code className="rounded bg-muted px-1 font-mono">{[...(newParent ? [newParent.path_slug || newParent.slug] : []), team.slug].join("/")}</code></li>
                  <li>Depth {depthOf(tree, team.internal_id)} → {targetPath.length}</li>
                </ul>
              </div>
            </div>
          </div>
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        </div>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={() => onOpenChange(false)} disabled={pending}>Cancel</Button>
          <Button type="button" onClick={() => void submit()} disabled={unchanged || pending}>
            {pending ? <Loader2 className="size-4 animate-spin" aria-hidden /> : null}
            {newParent ? `Move ${team.name} to ${newParent.name}` : `Make ${team.name} top-level`}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
