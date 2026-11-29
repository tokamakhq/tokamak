import type { ScopeKind } from "@/services/rbac-service";

// Scope tier is retained as a vestigial type for components that still
// destructure it; the override tier is empty.
export type ScopeTier = "primary" | "override";

export type ScopeNode = {
  kind: ScopeKind;
  label: string;
  tier: ScopeTier;
  parent?: ScopeKind;
  description: string;
  children?: ScopeNode[];
};

// Two-tier principal hierarchy: platform contains organizations. Roles are
// granted at one of those two scopes; everything else (models, usage limits,
// members) is a resource inside an organization, not a scope.
export const SCOPE_TREE: ScopeNode = {
  kind: "platform",
  label: "Platform",
  tier: "primary",
  description: "Site-wide roles. Granted to operators, not to product users.",
  children: [
    {
      kind: "org",
      label: "Organization",
      tier: "primary",
      parent: "platform",
      description:
        "Primary access lever. Organization roles grant baseline access to the org's members, models and usage limits.",
    },
  ],
};

export function flattenScopeTree(): ScopeNode[] {
  const out: ScopeNode[] = [];
  const walk = (node: ScopeNode) => {
    out.push(node);
    for (const child of node.children ?? []) walk(child);
  };
  walk(SCOPE_TREE);
  return out;
}

const SCOPE_INDEX: Map<ScopeKind, ScopeNode> = new Map(
  flattenScopeTree().map((n) => [n.kind, n]),
);

export function scopeNodeFor(kind: ScopeKind): ScopeNode | undefined {
  return SCOPE_INDEX.get(kind);
}

export function primaryScopes(): ScopeNode[] {
  return flattenScopeTree().filter((n) => n.tier === "primary");
}

// overrideScopes / isOverrideScope retained as no-ops so existing UI
// composition keeps compiling. They always return empty / false after
// the override-scope retirement.
export function overrideScopes(): ScopeNode[] {
  return [];
}

export function isOverrideScope(_kind: ScopeKind): boolean {
  return false;
}

// Scope kinds tracked by the centralized RBAC UI, in canonical order.
export const SCOPE_KINDS_TRACKED: ScopeKind[] = flattenScopeTree().map(
  (n) => n.kind,
);
