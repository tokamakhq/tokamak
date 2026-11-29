import { useEffect, useMemo, useState } from "react";
import { Plus } from "lucide-react";
import ELK, { type ElkNode } from "elkjs/lib/elk.bundled.js";
import ReactFlow, {
  Background,
  Controls,
  Handle,
  MiniMap,
  Position,
  type Edge,
  type Node,
  type NodeProps,
} from "reactflow";

import "reactflow/dist/style.css";

import { Badge } from "@tokamak/ui";
import { cn } from "@/lib/utils";
import type {
  RBACPermission,
  RBACRole,
  RBACRoleDetail,
  ScopeKind,
} from "@/services/rbac-service";

import { RBAC_COPY } from "./rbac-copy";
import {
  flattenScopeTree,
} from "./rbac-scope-tree";

type RoleEntry = {
  role: RBACRole;
  permissionCount: number;
  inheritedFromNames: string[];
};

type ScopeCardData = {
  scopeKind: ScopeKind;
  label: string;
  tier: "primary" | "override";
  roles: RoleEntry[];
  onOpenRole: (role: RBACRole) => void;
  onCreate?: () => void;
};

type RBACDiagramProps = {
  roles: RBACRole[];
  roleDetails: Map<number, RBACRoleDetail>;
  permissions: RBACPermission[];
  onOpenRole: (role: RBACRole) => void;
  /**
   * Omitted when the role model is frozen: there is no create affordance to
   * offer, so the scope cards render without one rather than showing a control
   * whose only outcome is a 409.
   */
  onCreateRoleAtScope?: (scope: ScopeKind) => void;
};

const elk = new ELK();

const SCOPE_HEADER_COLOR: Record<ScopeKind, string> = {
  platform: "bg-purple-600 text-white",
  org: "bg-blue-600 text-white",
};

const CARD_WIDTH = 240;
const CARD_HEADER_HEIGHT = 36;
const CARD_FOOTER_HEIGHT = 38;
const CARD_ROW_HEIGHT = 32;
const CARD_EMPTY_BODY_HEIGHT = 28;
const CARD_VERTICAL_PADDING = 12;

function estimateCardHeight(roleCount: number): number {
  const body =
    roleCount === 0
      ? CARD_EMPTY_BODY_HEIGHT
      : roleCount * CARD_ROW_HEIGHT;
  return (
    CARD_HEADER_HEIGHT +
    CARD_VERTICAL_PADDING +
    body +
    CARD_FOOTER_HEIGHT
  );
}

function ScopeCardNode({ data }: NodeProps<ScopeCardData>) {
  const headerClass = SCOPE_HEADER_COLOR[data.scopeKind] ?? "bg-slate-600 text-white";
  return (
    <div
      className={cn(
        "rounded-lg border bg-card text-card-foreground shadow-md",
        data.tier === "override"
          ? "border-2 border-dashed border-amber-400/80"
          : "border border-border",
      )}
      style={{ width: CARD_WIDTH }}
    >
      <Handle type="target" position={Position.Top} className="!opacity-0" />
      <header
        className={cn(
          "flex items-center justify-between rounded-t-lg px-3 py-2 text-[11px] font-semibold uppercase tracking-wide",
          headerClass,
        )}
      >
        <span className="truncate">{data.label}</span>
        <span className="flex items-center gap-1.5">
          <span className="text-[10px] opacity-90">
            {RBAC_COPY.diagram.rolesCount(data.roles.length)}
          </span>
          {data.tier === "override" && (
            <span className="rounded bg-white/25 px-1.5 py-0.5 text-[9px] font-bold uppercase tracking-wider">
              {RBAC_COPY.diagram.overridePill}
            </span>
          )}
        </span>
      </header>
      <div className="flex flex-col gap-1 p-2">
        {data.roles.length === 0 ? (
          <p className="px-1 py-0.5 text-[11px] italic text-muted-foreground">
            {RBAC_COPY.diagram.emptyRoles}
          </p>
        ) : (
          data.roles.map((entry) => (
            <button
              key={entry.role.ID}
              type="button"
              onClick={(e) => {
                e.stopPropagation();
                data.onOpenRole(entry.role);
              }}
              className={cn(
                "group flex w-full items-center justify-between gap-2 rounded-md border px-2 py-1 text-left text-xs transition-colors",
                entry.role.IsSystem
                  ? "border-blue-500/30 bg-blue-500/10 text-blue-900 hover:bg-blue-500/20 dark:text-blue-100"
                  : "border-border bg-muted/40 hover:bg-muted",
              )}
              title={String(entry.role.Name)}
            >
              <span className="flex min-w-0 flex-col">
                <span className="truncate font-medium">
                  {entry.role.DisplayName || String(entry.role.Name)}
                </span>
                {entry.inheritedFromNames.length > 0 && (
                  <span className="truncate text-[10px] italic text-muted-foreground">
                    {RBAC_COPY.diagram.inheritsPrefix}
                    {entry.inheritedFromNames.join(", ")}
                  </span>
                )}
              </span>
              <Badge variant="secondary" className="h-4 shrink-0 px-1.5 text-[10px]">
                {entry.permissionCount}
              </Badge>
            </button>
          ))
        )}
        {data.onCreate && (
          <button
            type="button"
            onClick={(e) => {
              e.stopPropagation();
              data.onCreate?.();
            }}
            className="mt-1 flex w-full items-center justify-center gap-1 rounded-md border border-dashed border-border px-2 py-1 text-[11px] font-medium text-muted-foreground transition-colors hover:border-primary/50 hover:bg-accent hover:text-accent-foreground"
          >
            <Plus className="size-3" />
            {RBAC_COPY.diagram.addRole}
          </button>
        )}
      </div>
      <Handle type="source" position={Position.Bottom} className="!opacity-0" />
    </div>
  );
}

const NODE_TYPES = { scope: ScopeCardNode };

type LevelLabel = {
  text: string;
  yMin: number;
  yMax: number;
};

function levelKeyForScope(kind: ScopeKind): keyof typeof RBAC_COPY.diagram.levelLabels {
  if (kind === "platform") return "platform";
  return "org";
}

export default function RBACDiagram({
  roles,
  roleDetails,
  onOpenRole,
  onCreateRoleAtScope,
}: RBACDiagramProps) {
  const [layoutedNodes, setLayoutedNodes] = useState<Node[]>([]);
  const [layoutedEdges, setLayoutedEdges] = useState<Edge[]>([]);
  const [layoutPending, setLayoutPending] = useState(true);
  const [levelLabels, setLevelLabels] = useState<LevelLabel[]>([]);

  const rolesByScope = useMemo(() => {
    const out = new Map<ScopeKind, RBACRole[]>();
    for (const role of roles) {
      const list = out.get(role.ScopeKind) ?? [];
      list.push(role);
      out.set(role.ScopeKind, list);
    }
    for (const list of out.values()) {
      list.sort((a, b) => {
        if (a.IsSystem !== b.IsSystem) return a.IsSystem ? -1 : 1;
        return String(a.Name).localeCompare(String(b.Name));
      });
    }
    return out;
  }, [roles]);

  const inheritedFromByRoleID = useMemo(() => {
    const out = new Map<number, string[]>();
    for (const role of roles) {
      const detail = roleDetails.get(role.ID);
      if (!detail?.inherits_from) continue;
      const names = detail.inherits_from.map(
        (ref) =>
          ref.display_name || String(ref.role_name) || `role #${ref.role_id}`,
      );
      if (names.length > 0) out.set(role.ID, names);
    }
    return out;
  }, [roles, roleDetails]);

  const { rawNodes, rawEdges } = useMemo(() => {
    const scopeNodes: Node[] = [];
    const edges: Edge[] = [];

    for (const node of flattenScopeTree()) {
      const rolesAtScope = rolesByScope.get(node.kind) ?? [];
      const entries: RoleEntry[] = rolesAtScope.map((role) => {
        const detail = roleDetails.get(role.ID);
        const direct = detail?.direct_permission_ids?.length ?? 0;
        const effective = detail?.effective_permission_ids?.length ?? direct;
        return {
          role,
          permissionCount: effective,
          inheritedFromNames: inheritedFromByRoleID.get(role.ID) ?? [],
        };
      });
      const height = estimateCardHeight(entries.length);
      scopeNodes.push({
        id: `scope:${node.kind}`,
        type: "scope",
        position: { x: 0, y: 0 },
        width: CARD_WIDTH,
        height,
        data: {
          scopeKind: node.kind,
          label: node.label,
          tier: node.tier,
          roles: entries,
          onOpenRole,
          onCreate: onCreateRoleAtScope
            ? () => onCreateRoleAtScope(node.kind)
            : undefined,
        } satisfies ScopeCardData,
      });
      if (node.parent) {
        edges.push({
          id: `containment:${node.parent}->${node.kind}`,
          source: `scope:${node.parent}`,
          target: `scope:${node.kind}`,
          style: { strokeWidth: 1.5, stroke: "#94a3b8" },
          animated: false,
        });
      }
    }

    return { rawNodes: scopeNodes, rawEdges: edges };
  }, [
    inheritedFromByRoleID,
    onCreateRoleAtScope,
    onOpenRole,
    roleDetails,
    rolesByScope,
  ]);

  useEffect(() => {
    let cancelled = false;
    setLayoutPending(true);

    const elkGraph: ElkNode = {
      id: "root",
      layoutOptions: {
        "elk.algorithm": "layered",
        "elk.direction": "DOWN",
        "elk.layered.spacing.nodeNodeBetweenLayers": "70",
        "elk.spacing.nodeNode": "40",
        "elk.layered.nodePlacement.strategy": "BRANDES_KOEPF",
        "elk.layered.crossingMinimization.semiInteractive": "true",
      },
      children: rawNodes.map((n) => ({
        id: n.id,
        width: n.width ?? CARD_WIDTH,
        height: n.height ?? estimateCardHeight(0),
      })),
      edges: rawEdges.map((e) => ({
        id: e.id,
        sources: [e.source],
        targets: [e.target],
      })),
    };

    elk
      .layout(elkGraph)
      .then((laid) => {
        if (cancelled) return;
        const positions = new Map<
          string,
          { x: number; y: number; height: number }
        >();
        for (const child of laid.children ?? []) {
          positions.set(child.id, {
            x: child.x ?? 0,
            y: child.y ?? 0,
            height: child.height ?? 0,
          });
        }
        const placed = rawNodes.map((n) => ({
          ...n,
          position: {
            x: positions.get(n.id)?.x ?? 0,
            y: positions.get(n.id)?.y ?? 0,
          },
        }));

        const labelsByLevel = new Map<
          keyof typeof RBAC_COPY.diagram.levelLabels,
          { yMin: number; yMax: number }
        >();
        for (const node of rawNodes) {
          const data = node.data as ScopeCardData;
          const pos = positions.get(node.id);
          if (!pos) continue;
          const key = levelKeyForScope(data.scopeKind);
          const yTop = pos.y;
          const yBottom = pos.y + pos.height;
          const existing = labelsByLevel.get(key);
          labelsByLevel.set(
            key,
            existing
              ? {
                  yMin: Math.min(existing.yMin, yTop),
                  yMax: Math.max(existing.yMax, yBottom),
                }
              : { yMin: yTop, yMax: yBottom },
          );
        }
        const labels: LevelLabel[] = [];
        const order: Array<keyof typeof RBAC_COPY.diagram.levelLabels> = [
          "platform",
          "org",
        ];
        for (const key of order) {
          const range = labelsByLevel.get(key);
          if (!range) continue;
          labels.push({
            text: RBAC_COPY.diagram.levelLabels[key],
            yMin: range.yMin,
            yMax: range.yMax,
          });
        }

        setLayoutedNodes(placed);
        setLayoutedEdges(rawEdges);
        setLevelLabels(labels);
        setLayoutPending(false);
      })
      .catch(() => {
        if (cancelled) return;
        setLayoutedNodes(rawNodes);
        setLayoutedEdges(rawEdges);
        setLevelLabels([]);
        setLayoutPending(false);
      });

    return () => {
      cancelled = true;
    };
  }, [rawNodes, rawEdges]);

  return (
    <div className="relative h-[720px] w-full overflow-hidden rounded-lg border bg-muted/10">
      {layoutPending && (
        <div className="absolute inset-0 z-10 flex items-center justify-center bg-background/60 text-sm text-muted-foreground">
          {RBAC_COPY.diagram.loading}
        </div>
      )}
      <ReactFlow
        nodes={layoutedNodes}
        edges={layoutedEdges}
        nodeTypes={NODE_TYPES}
        fitView
        fitViewOptions={{ padding: 0.18 }}
        nodesDraggable={false}
        nodesConnectable={false}
        elementsSelectable
        proOptions={{ hideAttribution: true }}
      >
        <Background gap={20} color="#e2e8f0" />
        <Controls showInteractive={false} />
        <MiniMap
          pannable
          zoomable
          nodeStrokeColor={(n) => {
            const data = n.data as ScopeCardData | undefined;
            if (!data) return "#94a3b8";
            return data.tier === "override" ? "#f59e0b" : "#3b82f6";
          }}
          nodeColor={(n) => {
            const data = n.data as ScopeCardData | undefined;
            return data?.tier === "override" ? "#fef3c7" : "#dbeafe";
          }}
        />
      </ReactFlow>

      <LevelLabelsOverlay labels={levelLabels} />

      <div className="pointer-events-none absolute bottom-2 left-14 flex flex-wrap gap-2 rounded-md border bg-card/90 px-2 py-1 text-[10px] text-muted-foreground shadow-sm backdrop-blur">
        <LegendSwatch
          color="border-border bg-card"
          label={RBAC_COPY.diagram.legendPrimary}
        />
        <LegendSwatch
          color="border-amber-400/80 border-dashed border-2 bg-card"
          label={RBAC_COPY.diagram.legendOverride}
        />
      </div>
    </div>
  );
}

function LevelLabelsOverlay({ labels }: { labels: LevelLabel[] }) {
  if (labels.length === 0) return null;
  // The label column is positioned absolutely inside the diagram container
  // and does not pan/zoom with the React Flow viewport. We use the laid-out Y
  // coordinates to size each band approximately; the height of the React Flow
  // viewport vs. the laid-out coordinate space is unknown, so we render a
  // simple proportional band stack at the left edge.
  const totalSpan =
    labels[labels.length - 1].yMax - labels[0].yMin || 1;
  return (
    <div className="pointer-events-none absolute left-0 top-0 flex h-full w-12 flex-col items-stretch border-r border-border bg-muted/40">
      {labels.map((label) => {
        const fraction = (label.yMax - label.yMin) / totalSpan;
        return (
          <div
            key={label.text}
            className="flex flex-1 items-center justify-center px-1 text-[10px] font-semibold uppercase tracking-wider text-muted-foreground"
            style={{ flexGrow: Math.max(fraction, 0.1) }}
          >
            <span className="rotate-180 [writing-mode:vertical-rl]">
              {label.text}
            </span>
          </div>
        );
      })}
    </div>
  );
}

function LegendSwatch({ color, label }: { color: string; label: string }) {
  return (
    <span className="inline-flex items-center gap-1">
      <span className={cn("inline-block size-3 rounded border", color)} />
      <span>{label}</span>
    </span>
  );
}
