import type { OrgTeam, OrgTeamKind } from "@/services/admin-service";

// Pure hierarchy helpers for the People pages.
//
// The server sends every team with its parent_id, depth and path; what the
// page needs on top is the questions a TREE answers — children, descendants,
// roll-ups, valid move targets — and those are cheap to compute once per
// render from the flat list. Nothing here fetches.

/** Five levels: a root plus at most four ancestors (core ck_teams_max_depth). */
export const MAX_TEAM_DEPTH = 5;

export interface TeamTree {
  byId: Map<number, OrgTeam>;
  /** Direct children per team id, sorted by name; roots under key 0. */
  children: Map<number, OrgTeam[]>;
  roots: OrgTeam[];
}

const byName = (a: OrgTeam, b: OrgTeam) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }) || a.internal_id - b.internal_id;

/** Sort siblings by name, case-insensitively, stable on id. */
export function sortSiblings(teams: OrgTeam[]): OrgTeam[] {
  return [...teams].sort(byName);
}

/**
 * Index a flat team list. A team whose parent is not in the list (archived, or
 * filtered out) is treated as a root so no team disappears from the page.
 */
export function buildTeamTree(teams: OrgTeam[]): TeamTree {
  const byId = new Map<number, OrgTeam>();
  for (const t of teams) byId.set(t.internal_id, t);
  const children = new Map<number, OrgTeam[]>();
  const roots: OrgTeam[] = [];
  for (const t of teams) {
    const parent = t.parent_id != null && byId.has(t.parent_id) ? t.parent_id : null;
    if (parent === null) roots.push(t);
    else children.set(parent, [...(children.get(parent) ?? []), t]);
  }
  for (const [k, v] of children) children.set(k, sortSiblings(v));
  return { byId, children, roots: sortSiblings(roots) };
}

export function childrenOf(tree: TeamTree, teamId: number): OrgTeam[] {
  return tree.children.get(teamId) ?? [];
}

/** Every team beneath teamId, depth-first, EXCLUDING teamId itself. */
export function descendantsOf(tree: TeamTree, teamId: number): OrgTeam[] {
  const out: OrgTeam[] = [];
  const walk = (id: number) => {
    for (const c of childrenOf(tree, id)) {
      out.push(c);
      walk(c.internal_id);
    }
  };
  walk(teamId);
  return out;
}

/** teamId followed by every descendant id — the "team and its sub-teams" set. */
export function subtreeIds(tree: TeamTree, teamId: number): number[] {
  return [teamId, ...descendantsOf(tree, teamId).map((t) => t.internal_id)];
}

/** Root-first chain of ancestors, computed from the tree (not the stored path). */
export function ancestorsOf(tree: TeamTree, teamId: number): OrgTeam[] {
  const chain: OrgTeam[] = [];
  let cur = tree.byId.get(teamId);
  const seen = new Set<number>();
  while (cur && cur.parent_id != null && !seen.has(cur.internal_id)) {
    seen.add(cur.internal_id);
    const p = tree.byId.get(cur.parent_id);
    if (!p) break;
    chain.unshift(p);
    cur = p;
  }
  return chain;
}

/** Names from the root to the team inclusive; the team alone when it is a root. */
export function pathOf(tree: TeamTree, teamId: number): string[] {
  const t = tree.byId.get(teamId);
  if (!t) return [];
  if (t.path_names && t.path_names.length > 0) return t.path_names;
  return [...ancestorsOf(tree, teamId).map((a) => a.name), t.name];
}

export function depthOf(tree: TeamTree, teamId: number): number {
  return ancestorsOf(tree, teamId).length;
}

/** Levels in the subtree counting the team itself: 1 for a leaf. */
export function subtreeHeight(tree: TeamTree, teamId: number): number {
  let h = 1;
  for (const c of childrenOf(tree, teamId)) h = Math.max(h, subtreeHeight(tree, c.internal_id) + 1);
  return h;
}

export interface FlatNode {
  team: OrgTeam;
  depth: number;
  hasChildren: boolean;
}

/**
 * The tree in reading order (each parent followed by its subtree), for a table
 * that indents rows. `open` decides which subtrees are shown; a closed node
 * hides its descendants. `sortChildren` orders siblings; defaults to name.
 */
export function flattenTree(tree: TeamTree, open: (teamId: number) => boolean, sortChildren?: (siblings: OrgTeam[]) => OrgTeam[]): FlatNode[] {
  const out: FlatNode[] = [];
  const order = sortChildren ?? ((s: OrgTeam[]) => s);
  const walk = (nodes: OrgTeam[], depth: number) => {
    for (const t of order(nodes)) {
      const kids = childrenOf(tree, t.internal_id);
      out.push({ team: t, depth, hasChildren: kids.length > 0 });
      if (kids.length > 0 && open(t.internal_id)) walk(kids, depth + 1);
    }
  };
  walk(tree.roots, 0);
  return out;
}

export interface UsageRoll {
  requests: number;
  tokens: number;
  cost: number;
}

/**
 * Fold per-team usage up the tree: each team's total is its own figures plus
 * every descendant's. Attribution itself never moves — a row is recorded
 * against exactly one team — so this is a read-time sum, and a team with no
 * row of its own still gets its children's total.
 */
export function rollUpUsage(tree: TeamTree, direct: (teamId: number) => UsageRoll | null): Map<number, UsageRoll> {
  const out = new Map<number, UsageRoll>();
  const total = (id: number): UsageRoll => {
    const cached = out.get(id);
    if (cached) return cached;
    const own = direct(id) ?? { requests: 0, tokens: 0, cost: 0 };
    const sum = { ...own };
    for (const c of childrenOf(tree, id)) {
      const ct = total(c.internal_id);
      sum.requests += ct.requests;
      sum.tokens += ct.tokens;
      sum.cost += ct.cost;
    }
    out.set(id, sum);
    return sum;
  };
  for (const id of tree.byId.keys()) total(id);
  return out;
}

/** The kind the New team dialog proposes under a parent of the given kind. */
export function suggestedKindKey(parentKindKey: string | null | undefined): string {
  return parentKindKey === "department" ? "sub_department" : "team";
}

/**
 * Where a team may be moved: any team that is not itself, not one of its own
 * descendants, and whose depth leaves room for the moved subtree within
 * MAX_TEAM_DEPTH. The root (parent null) is always valid.
 */
export function validMoveTargets(tree: TeamTree, teamId: number): Set<number> {
  const out = new Set<number>();
  const excluded = new Set(subtreeIds(tree, teamId));
  const height = subtreeHeight(tree, teamId);
  for (const t of tree.byId.values()) {
    if (excluded.has(t.internal_id) || t.archived) continue;
    if (depthOf(tree, t.internal_id) + 1 + height > MAX_TEAM_DEPTH) continue;
    out.add(t.internal_id);
  }
  return out;
}

/** Whether a new team can be created under this parent without breaking the depth cap. */
export function canAddChild(tree: TeamTree, parentId: number | null): boolean {
  if (parentId === null) return true;
  if (!tree.byId.has(parentId)) return false;
  return depthOf(tree, parentId) + 2 <= MAX_TEAM_DEPTH;
}

/** Resolve a kind by id, else by key, else null. */
export function kindOf(team: Pick<OrgTeam, "kind" | "kind_id">, kinds: OrgTeamKind[]): OrgTeamKind | null {
  if (team.kind) return team.kind;
  return kinds.find((k) => k.id === team.kind_id) ?? null;
}
