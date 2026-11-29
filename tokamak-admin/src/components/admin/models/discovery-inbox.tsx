import { useEffect, useRef, useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { ArrowLeft, Loader2, RefreshCw, Search } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  Input,
  PageHeader,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Tabs,
  TabsList,
  TabsTrigger,
  toast,
} from "@tokamak/ui";

import { catalogAdminService } from "@/services/admin-service";
import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import {
  COST_EDITS_DISABLED_REASON,
  COST_EDITS_ENABLED,
  errorText,
  isConflictError,
  seenCostVersions,
  providerLabel,
  summarisePrice,
} from "./catalog-model";
import { CatalogAccessGate } from "./catalog-access";
import { LifecycleBadge } from "./models-list";
import { ReasonDialog } from "./reason-dialog";

// costSourceLabel names a cost in effect by where it came from.
function costSourceLabel(source: CatalogCostVersion["source"]): string {
  switch (source) {
    case "legacy":
      return "Legacy cost";
    case "synced":
      return "Synced cost";
    default:
      return "Manual cost";
  }
}

const VIEWS: { value: CatalogDiscoveryView; label: string; hint: string }[] = [
  { value: "new", label: "New", hint: "Listed by a provider, offered by no model, not ignored." },
  {
    value: "price_changed",
    label: "Cost changed",
    hint: "The provider now reports a cost that differs from the cost in effect.",
  },
  { value: "gone", label: "Gone", hint: "Mapped offerings the provider's recent syncs no longer list." },
];

type Pending =
  | { kind: "ignore"; row: CatalogDiscoveredModel }
  | { kind: "decide"; row: CatalogDiscoveredModel; accept: boolean }
  | { kind: "map"; row: CatalogDiscoveredModel };

function when(iso: string | null | undefined): string {
  return iso ? new Date(iso).toLocaleString() : "—";
}

// What providers' syncs have listed. In inbox sync mode sync only
// discovers, and this is where an admin maps a new upstream model to a model,
// creates a model for it or ignores it; in the default (legacy) sync mode sync
// still adds served provider models itself. Either way the admin decides on
// reported cost changes here.
export function DiscoveryInbox() {
  return (
    <CatalogAccessGate>
      <DiscoveryInboxBody />
    </CatalogAccessGate>
  );
}

function DiscoveryInboxBody() {
  const navigate = useNavigate();
  const [view, setView] = useState<CatalogDiscoveryView>("new");
  const [rows, setRows] = useState<CatalogDiscoveredModel[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [query, setQuery] = useState("");
  const [pending, setPending] = useState<Pending | null>(null);

  const providerNames = useCatalogAdminStore((s) => s.providerNames);
  const resolveProviderNames = useCatalogAdminStore((s) => s.resolveProviderNames);
  // Only the newest load may write: a refresh or a tab change supersedes the
  // one before it, and an unmounted page takes nothing.
  const loadGeneration = useRef(0);

  async function load(v: CatalogDiscoveryView) {
    const generation = ++loadGeneration.current;
    try {
      const res = await catalogAdminService.listDiscovery({ view: v });
      if (generation !== loadGeneration.current) return;
      setRows(res.data ?? []);
      setError(null);
      void resolveProviderNames((res.data ?? []).map((r) => r.provider_id));
    } catch (err) {
      if (generation !== loadGeneration.current) return;
      setError(errorText(err, "Failed to load the inbox"));
    }
  }

  useEffect(() => {
    // State changes in load() happen after its await.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load(view);
    const generations = loadGeneration;
    return () => {
      generations.current += 1;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [view]);

  // Provider, the view's one or two figures, last seen, actions.
  const columns = view === "price_changed" ? 5 : 4;

  const q = query.trim().toLowerCase();
  const visible = (rows ?? []).filter(
    (r) =>
      !q ||
      r.upstream_model_id.toLowerCase().includes(q) ||
      (r.suggested_model_public_id ?? "").toLowerCase().includes(q) ||
      providerLabel(r.provider_id, providerNames).toLowerCase().includes(q),
  );
  const hint = VIEWS.find((v) => v.value === view)?.hint;

  function replace(row: CatalogDiscoveredModel) {
    // A handled row leaves this view.
    setRows((prev) => (prev ?? []).filter((r) => r.id !== row.id));
  }

  return (
    <div className="space-y-6">
      <Button variant="ghost" size="sm" asChild>
        <Link to="/models">
          <ArrowLeft className="mr-2 h-4 w-4" />
          Models
        </Link>
      </Button>
      <PageHeader
        title="Discovery inbox"
        description="What providers' syncs listed. Nothing here is served until it is mapped to a model."
        actions={
          <Button variant="outline" onClick={() => void load(view)}>
            <RefreshCw className="mr-2 h-4 w-4" />
            Refresh
          </Button>
        }
      />

      <div className="flex flex-wrap items-center gap-3">
        <Tabs
          value={view}
          onValueChange={(v) => {
            setRows(null);
            setView(v as CatalogDiscoveryView);
          }}
        >
          <TabsList aria-label="Inbox view">
            {VIEWS.map((v) => (
              <TabsTrigger key={v.value} value={v.value}>
                {v.label}
              </TabsTrigger>
            ))}
          </TabsList>
        </Tabs>
        <div className="relative min-w-[220px] max-w-sm flex-1">
          <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            className="pl-9"
            placeholder="Filter by upstream id, suggestion or provider"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </div>
      </div>
      {hint && <p className="text-sm text-muted-foreground">{hint}</p>}
      {view === "price_changed" && !COST_EDITS_ENABLED && (
        <p className="text-sm text-muted-foreground">
          "Use the synced cost" is not available yet. {COST_EDITS_DISABLED_REASON}
        </p>
      )}
      {error && (
        <p className="text-sm text-destructive" role="alert">
          {error}
        </p>
      )}

      <div className="overflow-hidden rounded-lg border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Provider · upstream id</TableHead>
              {view === "new" && <TableHead>Reported cost</TableHead>}
              {view === "price_changed" && <TableHead>Cost in effect</TableHead>}
              {view === "price_changed" && <TableHead>Newest synced cost</TableHead>}
              {view === "gone" && <TableHead>Missed syncs</TableHead>}
              <TableHead>Last seen</TableHead>
              <TableHead className="text-right">Actions</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows === null && !error ? (
              <TableRow>
                <TableCell colSpan={columns} className="py-10 text-center">
                  <Loader2 className="mx-auto h-5 w-5 animate-spin text-muted-foreground" />
                </TableCell>
              </TableRow>
            ) : visible.length === 0 ? (
              <TableRow>
                <TableCell colSpan={columns} className="py-10 text-center text-muted-foreground">
                  Nothing here.
                </TableCell>
              </TableRow>
            ) : (
              visible.map((r) => (
                <TableRow key={r.id}>
                  <TableCell>
                    <div className="text-xs text-muted-foreground">{providerLabel(r.provider_id, providerNames)}</div>
                    <code className="text-sm">{r.upstream_model_id}</code>
                    {r.suggested_model_public_id && (
                      <div className="text-xs text-muted-foreground">suggested {r.suggested_model_public_id}</div>
                    )}
                  </TableCell>
                  {view === "new" && <TableCell className="text-xs">{summarisePrice(r.reported_price)}</TableCell>}
                  {view === "price_changed" && (
                    <TableCell className="text-xs">
                      {r.effective_cost && (
                        <div className="text-muted-foreground">{costSourceLabel(r.effective_cost.source)}</div>
                      )}
                      {summarisePrice(r.effective_cost?.price)}
                    </TableCell>
                  )}
                  {view === "price_changed" && (
                    <TableCell className="text-xs">{summarisePrice(r.newest_synced_cost?.price)}</TableCell>
                  )}
                  {view === "gone" && (
                    <TableCell className="text-xs">
                      {r.missed_syncs ?? 0}
                      {r.paused_at && <div className="text-muted-foreground">paused {when(r.paused_at)}</div>}
                    </TableCell>
                  )}
                  <TableCell className="text-xs">{when(r.last_seen_at)}</TableCell>
                  <TableCell className="text-right">
                    <div className="flex flex-wrap justify-end gap-2">
                      {view === "new" && (
                        <>
                          <Button size="sm" onClick={() => setPending({ kind: "map", row: r })}>
                            Map to a model
                          </Button>
                          <Button
                            size="sm"
                            variant="outline"
                            onClick={() =>
                              void navigate({
                                to: "/models/new",
                                search: {
                                  discovered: r.id,
                                  suggested: r.suggested_model_public_id ?? undefined,
                                },
                              })
                            }
                          >
                            New model
                          </Button>
                          <Button size="sm" variant="ghost" onClick={() => setPending({ kind: "ignore", row: r })}>
                            Ignore
                          </Button>
                        </>
                      )}
                      {view === "price_changed" && (
                        <>
                          <Button
                            size="sm"
                            disabled={!COST_EDITS_ENABLED}
                            title={COST_EDITS_ENABLED ? undefined : COST_EDITS_DISABLED_REASON}
                            onClick={() => setPending({ kind: "decide", row: r, accept: true })}
                          >
                            Use the synced cost
                          </Button>
                          <Button
                            size="sm"
                            variant="outline"
                            onClick={() => setPending({ kind: "decide", row: r, accept: false })}
                          >
                            Keep the current cost
                          </Button>
                        </>
                      )}
                      {view === "gone" && r.offering_id !== null && (
                        <span className="text-xs text-muted-foreground">offering {r.offering_id}</span>
                      )}
                    </div>
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>

      {pending?.kind === "ignore" && (
        <ReasonDialog
          open
          onOpenChange={(o) => !o && setPending(null)}
          title={`Ignore ${pending.row.upstream_model_id}`}
          description="It leaves the inbox. Ignoring it again later changes nothing."
          confirmLabel="Ignore"
          onConfirm={async (reason) => {
            replace(await catalogAdminService.ignoreDiscovered(pending.row.id, reason));
            toast.success("Ignored");
          }}
        />
      )}
      {pending?.kind === "decide" && (
        <ReasonDialog
          open
          onOpenChange={(o) => !o && setPending(null)}
          title={pending.accept ? "Use the synced cost" : "Keep the current cost"}
          description={(() => {
            const current = (pending.row.effective_cost
              ? costSourceLabel(pending.row.effective_cost.source)
              : "Current cost"
            ).toLowerCase();
            return pending.accept
              ? `Closes the ${current} so the provider's synced cost applies.`
              : `Keeps the ${current} and marks this change as seen.`;
          })()}
          confirmLabel="Confirm"
          onConfirm={async (reason) => {
            try {
              replace(
                await catalogAdminService.decideCost(
                  pending.row.id,
                  pending.accept,
                  reason,
                  seenCostVersions(pending.row),
                ),
              );
              toast.success("Recorded");
            } catch (err) {
              if (!isConflictError(err)) throw err;
              // The prices changed under the admin: say so, and show the
              // current row so the decision is made on what is there now.
              toast.error(errorText(err));
              setPending(null);
              void load(view);
            }
          }}
        />
      )}
      {pending?.kind === "map" && (
        <ChooseModelDialog
          row={pending.row}
          onOpenChange={(o) => !o && setPending(null)}
          onChoose={(model) =>
            void navigate({
              to: "/models/$modelId",
              params: { modelId: String(model.id) },
              search: { map: pending.row.id },
            })
          }
        />
      )}
    </div>
  );
}

// Picks the model a discovered row becomes an offering of; the mapping itself
// happens on that model's page, with a reason.
function ChooseModelDialog({
  row,
  onOpenChange,
  onChoose,
}: {
  row: CatalogDiscoveredModel;
  onOpenChange: (open: boolean) => void;
  onChoose: (model: CatalogModelSummary) => void;
}) {
  const [query, setQuery] = useState(row.suggested_model_public_id ?? row.upstream_model_id);
  const [models, setModels] = useState<CatalogModelSummary[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    const t = setTimeout(() => {
      catalogAdminService
        .listModels({ q: query.trim() || undefined })
        .then((res) => {
          if (!cancelled) {
            setModels(res.data ?? []);
            setError(null);
          }
        })
        .catch((err: unknown) => {
          if (!cancelled) setError(errorText(err, "Failed to load models"));
        });
    }, 250);
    return () => {
      cancelled = true;
      clearTimeout(t);
    };
  }, [query]);

  return (
    <Dialog open onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Map {row.upstream_model_id} to a model</DialogTitle>
          <DialogDescription>Choose the model this upstream model serves.</DialogDescription>
        </DialogHeader>
        <Input value={query} onChange={(e) => setQuery(e.target.value)} placeholder="Search models" />
        {error && <p className="text-sm text-destructive">{error}</p>}
        <div className="max-h-72 space-y-1 overflow-y-auto">
          {models === null ? (
            <Loader2 className="mx-auto h-5 w-5 animate-spin text-muted-foreground" />
          ) : models.length === 0 ? (
            <p className="py-4 text-center text-sm text-muted-foreground">
              No model matches. Create one with "New model" instead.
            </p>
          ) : (
            models.map((m) => (
              <button
                key={m.id}
                type="button"
                className="flex w-full items-center justify-between rounded-md border px-3 py-2 text-left text-sm hover:bg-muted/50"
                onClick={() => onChoose(m)}
              >
                <span>
                  <code>{m.public_id}</code>
                  {m.display_name !== m.public_id && (
                    <span className="ml-2 text-muted-foreground">{m.display_name}</span>
                  )}
                </span>
                <LifecycleBadge lifecycle={m.lifecycle} />
              </button>
            ))
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
