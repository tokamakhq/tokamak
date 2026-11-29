import { useEffect, useRef, useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  ArrowLeft,
  ArrowUpDown,
  CheckCircle2,
  CircleAlert,
  Loader2,
  MoreHorizontal,
  Pencil,
  Plus,
  RefreshCw,
  TriangleAlert,
} from "lucide-react";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PageHeader,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";

import { GoLiveRefusedError, catalogAdminService } from "@/services/admin-service";
import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import {
  errorText,
  attributesConflicts,
  attributesDraftFromModel,
  attributesFromDraft,
  closeOverrideIfOpen,
  createLatestRequest,
  defaultPriceTarget,
  goLiveState,
  isStaleOverrideClose,
  lifecycleActions,
  overridePriceTarget,
  summarisePrice,
  updateOfferingIfUpstream,
  type SellPriceTarget,
  type AttributesDraft,
  type LifecycleAction,
} from "./catalog-model";
import { CatalogAccessGate } from "./catalog-access";
import { CostHistoryDialog } from "./cost-history";
import { MapOfferingDialog } from "./map-offering-dialog";
import { LifecycleBadge } from "./models-list";
import { ModelAttributesFields } from "./new-model";
import { OfferingOrderDialog } from "./offering-order-dialog";
import { SellPriceDialog } from "./price-editor";
import { ReasonDialog, ReasonInput } from "./reason-dialog";

type Pending =
  | { kind: "lifecycle"; action: LifecycleAction }
  | { kind: "edit" }
  // A price editor's target is pinned when it opens.
  | { kind: "default-price"; target: SellPriceTarget }
  | { kind: "override"; offering: CatalogOffering; target: SellPriceTarget }
  | { kind: "close-override"; offering: CatalogOffering }
  | { kind: "offering"; offering: CatalogOffering; change: { active?: boolean; paused?: boolean }; title: string }
  | { kind: "order" }
  | { kind: "map" }
  | { kind: "costs"; offering: CatalogOffering };

function offeringStatus(o: CatalogOffering): { label: string; variant: "default" | "secondary" | "outline" | "destructive" } {
  if (!o.provider_active) return { label: "provider off", variant: "outline" };
  if (o.paused_at) {
    return { label: o.paused_reason === "missed_syncs" ? "paused: gone upstream" : "paused", variant: "secondary" };
  }
  if (!o.active) return { label: "inactive", variant: "outline" };
  return { label: "eligible", variant: "default" };
}

// One model: its lifecycle and go-live checklist, its default sell
// price, its offerings in route order with what each sells at and costs, and
// the sell-price history.
export function ModelDetail({ modelId, mapDiscoveredId }: { modelId: number; mapDiscoveredId?: number }) {
  return (
    <CatalogAccessGate>
      <ModelDetailBody modelId={modelId} mapDiscoveredId={mapDiscoveredId} />
    </CatalogAccessGate>
  );
}

function ModelDetailBody({ modelId, mapDiscoveredId }: { modelId: number; mapDiscoveredId?: number }) {
  const detailId = useCatalogAdminStore((s) => s.detailId);
  const storedDetail = useCatalogAdminStore((s) => s.detail);
  const status = useCatalogAdminStore((s) => s.detailStatus);
  const detailError = useCatalogAdminStore((s) => s.detailError);
  const loadModel = useCatalogAdminStore((s) => s.loadModel);
  const applyModel = useCatalogAdminStore((s) => s.applyModel);
  const applyOffering = useCatalogAdminStore((s) => s.applyOffering);
  const applyOfferings = useCatalogAdminStore((s) => s.applyOfferings);

  // The sell-price history and its last read's error, for the model they were
  // read for: another model's are not this one's.
  const [historyState, setHistoryState] = useState<{
    modelId: number;
    data: CatalogSellPriceHistory | null;
    error: string | null;
  } | null>(null);
  const [pending, setPending] = useState<Pending | null>(mapDiscoveredId ? { kind: "map" } : null);
  const [refusal, setRefusal] = useState<{ blocks: string[]; warnings: string[] } | null>(null);

  const detail = detailId === modelId ? storedDetail : null;
  const history = historyState?.modelId === modelId ? historyState.data : null;
  const historyError = historyState?.modelId === modelId ? historyState.error : null;

  // The model this page shows now (null once unmounted). A refresh asked for
  // by a write that finished after the operator moved to another model does
  // nothing: it would load that other model's data into this page.
  const mountedModel = useRef<number | null>(modelId);
  // Only the newest sell-price history read writes its result, and only for
  // the model it was sent for.
  const historyRequest = useRef(createLatestRequest());

  async function loadHistory(forModel: number = modelId) {
    const token = historyRequest.current.begin();
    const current = () => historyRequest.current.isCurrent(token) && mountedModel.current === forModel;
    try {
      const h = await catalogAdminService.listSellPrices(forModel);
      if (!current()) return;
      setHistoryState({ modelId: forModel, data: h, error: null });
    } catch (err) {
      if (current()) {
        const error = errorText(err, "Failed to load the sell-price history");
        setHistoryState((prev) => ({
          modelId: forModel,
          data: prev?.modelId === forModel ? prev.data : null,
          error,
        }));
      }
    }
  }

  // Reloads the model and its history, for the model still on the page. A
  // price editor never decides anything from these reads: its reload reads
  // its own scope.
  async function refresh(forModel: number = modelId) {
    if (mountedModel.current !== forModel) return;
    await Promise.all([loadModel(forModel), loadHistory(forModel)]);
  }

  useEffect(() => {
    mountedModel.current = modelId;
    // A history read for the previous model no longer writes.
    historyRequest.current.invalidate();
    // Initial fetch; state changes happen after the awaits.
    void refresh(modelId);
    return () => {
      mountedModel.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [modelId]);

  if (!detail) {
    if (status === "error") {
      return (
        <div className="space-y-3">
          <p className="text-sm text-destructive">{detailError}</p>
          <Button variant="outline" onClick={() => void refresh()}>
            Retry
          </Button>
        </div>
      );
    }
    return (
      <div className="flex justify-center py-12">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }

  const { model, offerings } = detail;
  const openDefault = history?.default.find((v) => v.open) ?? null;
  const hasDefaultSell = history ? openDefault !== null : offerings.some((o) => o.sell.source === "default");
  const checklist = goLiveState({ hasDefaultSell, offerings });
  const close = () => setPending(null);

  async function changeLifecycle(action: LifecycleAction, reason: string) {
    if (action.to === "draft") return;
    try {
      const res = await catalogAdminService.changeLifecycle(model.id, action.to, reason);
      applyModel(res.model);
      setRefusal(null);
      toast.success(`${model.public_id} is now ${res.model.lifecycle}`);
      for (const w of res.warnings ?? []) toast.warning(w);
    } catch (err) {
      if (err instanceof GoLiveRefusedError) {
        setRefusal({ blocks: err.blocks, warnings: err.warnings });
        throw new Error("The model cannot go live yet: see the checklist on the page.");
      }
      throw err;
    }
  }

  // o is the offering as the confirmation opened on it: the write is made
  // for its upstream id then, and refused once the offering was remapped.
  // That refusal reloads the page and keeps the dialog open with its note.
  async function updateOffering(o: CatalogOffering, change: { active?: boolean; paused?: boolean }, reason: string) {
    const forModel = model.id;
    let updated: CatalogOffering;
    try {
      updated = await updateOfferingIfUpstream(
        catalogAdminService,
        { id: o.id, upstreamModelId: o.upstream_model_id },
        change,
        reason,
      );
    } catch (err) {
      if (isStaleOverrideClose(err)) await refresh(forModel);
      throw err;
    }
    applyOffering(updated);
    await refresh(forModel);
  }

  // Closes only the override the dialog was opened on (o is the offering as
  // it was then). A stale refusal reloads the page and keeps the dialog open
  // with its note.
  async function closeOverride(o: CatalogOffering, reason: string) {
    const forModel = model.id;
    try {
      const updated = await closeOverrideIfOpen(catalogAdminService, o, reason);
      applyOffering(updated);
    } catch (err) {
      if (isStaleOverrideClose(err)) await refresh(forModel);
      throw err;
    }
    await refresh(forModel);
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
        title={
          <span className="flex items-center gap-3">
            <code>{model.public_id}</code>
            <LifecycleBadge lifecycle={model.lifecycle} />
          </span>
        }
        description={model.display_name !== model.public_id ? model.display_name : undefined}
        actions={
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" size="sm" onClick={() => void refresh(model.id)}>
              <RefreshCw className="mr-2 h-4 w-4" />
              Refresh
            </Button>
            <Button variant="outline" size="sm" onClick={() => setPending({ kind: "edit" })}>
              <Pencil className="mr-2 h-4 w-4" />
              Edit attributes
            </Button>
            {lifecycleActions(model.lifecycle).map((action) => (
              <Button
                key={action.to}
                size="sm"
                variant={action.to === "retired" ? "destructive" : "default"}
                onClick={() => setPending({ kind: "lifecycle", action })}
              >
                {action.label}
              </Button>
            ))}
          </div>
        }
      />

      {model.lifecycle !== "live" && (
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              {checklist.ready && !refusal ? (
                <CheckCircle2 className="h-4 w-4 text-success" />
              ) : (
                <CircleAlert className="h-4 w-4 text-destructive" />
              )}
              Go-live checklist
            </CardTitle>
            <CardDescription>
              Checked again by the server when the model goes live; its answer is the one that counts.
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-3 text-sm">
            {refusal && (
              <Alert variant="destructive">
                <AlertTitle>The server refused to take the model live</AlertTitle>
                <AlertDescription>
                  <ul className="list-disc pl-5">
                    {refusal.blocks.map((b) => (
                      <li key={b}>{b}</li>
                    ))}
                  </ul>
                </AlertDescription>
              </Alert>
            )}
            {checklist.blocks.length === 0 ? (
              <p className="text-muted-foreground">Nothing blocks it on this page.</p>
            ) : (
              <ul className="list-disc space-y-1 pl-5 text-destructive">
                {checklist.blocks.map((b) => (
                  <li key={b}>{b}</li>
                ))}
              </ul>
            )}
            {checklist.warnings.length > 0 && (
              <ul className="space-y-1">
                {checklist.warnings.map((w) => (
                  <li key={w} className="flex items-start gap-2 text-warning">
                    <TriangleAlert className="mt-0.5 h-4 w-4 shrink-0" />
                    {w}
                  </li>
                ))}
              </ul>
            )}
          </CardContent>
        </Card>
      )}

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Default sell price</CardTitle>
          <CardDescription>What callers pay through any offering without an override.</CardDescription>
        </CardHeader>
        <CardContent className="flex flex-wrap items-center justify-between gap-3 text-sm">
          {historyError ? (
            <span className="flex items-center gap-2 text-destructive" role="alert">
              Could not load the sell prices: {historyError}
              <Button variant="outline" size="sm" onClick={() => void loadHistory(model.id)}>
                Retry
              </Button>
            </span>
          ) : !history ? (
            <Loader2 className="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading sell prices" />
          ) : (
            <span>{openDefault ? summarisePrice(openDefault.price) : "No default sell price"}</span>
          )}
          {/* The editor saves only over the default version it opened on, known
              once the history has loaded; not on a history whose last read
              failed. */}
          <Button
            size="sm"
            disabled={!history || historyError !== null}
            onClick={() => history && !historyError && setPending({ kind: "default-price", target: defaultPriceTarget(history) })}
          >
            Set default price
          </Button>
        </CardContent>
      </Card>

      <section className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-lg font-semibold">Offerings</h2>
          <div className="flex gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={offerings.length < 2}
              onClick={() => setPending({ kind: "order" })}
            >
              <ArrowUpDown className="mr-2 h-4 w-4" />
              Change order
            </Button>
            <Button size="sm" onClick={() => setPending({ kind: "map" })}>
              <Plus className="mr-2 h-4 w-4" />
              Map offering
            </Button>
          </div>
        </div>
        <div className="overflow-hidden rounded-lg border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="w-10">#</TableHead>
                <TableHead>Provider · upstream id</TableHead>
                <TableHead>Status</TableHead>
                <TableHead>Sells at</TableHead>
                <TableHead>Costs</TableHead>
                <TableHead className="w-10" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {offerings.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={6} className="py-8 text-center text-muted-foreground">
                    No offering yet. Map one from what the providers listed.
                  </TableCell>
                </TableRow>
              ) : (
                offerings.map((o, i) => {
                  const st = offeringStatus(o);
                  return (
                    <TableRow key={o.id}>
                      <TableCell className="tabular-nums text-muted-foreground">{i + 1}</TableCell>
                      <TableCell>
                        <div className="font-medium">{o.provider_name}</div>
                        <code className="text-xs text-muted-foreground">{o.upstream_model_id}</code>
                      </TableCell>
                      <TableCell>
                        <Badge variant={st.variant}>{st.label}</Badge>
                        {o.missed_syncs > 0 && (
                          <div className="mt-1 text-xs text-muted-foreground">missed {o.missed_syncs} syncs</div>
                        )}
                      </TableCell>
                      <TableCell className="text-xs">
                        <div>{summarisePrice(o.sell.price)}</div>
                        <div className="text-muted-foreground">{o.sell.source}</div>
                      </TableCell>
                      <TableCell className="text-xs">
                        <div>{summarisePrice(o.cost.price)}</div>
                        <div className="text-muted-foreground">{o.cost.source}</div>
                      </TableCell>
                      <TableCell>
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button variant="ghost" size="icon" aria-label={`Actions for ${o.upstream_model_id}`}>
                              <MoreHorizontal className="h-4 w-4" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem onSelect={() => setPending({ kind: "override", offering: o, target: overridePriceTarget(o) })}>
                              Set override price
                            </DropdownMenuItem>
                            {o.sell.source === "override" && (
                              <DropdownMenuItem onSelect={() => setPending({ kind: "close-override", offering: o })}>
                                Remove override
                              </DropdownMenuItem>
                            )}
                            <DropdownMenuItem onSelect={() => setPending({ kind: "costs", offering: o })}>
                              Cost history
                            </DropdownMenuItem>
                            <DropdownMenuSeparator />
                            <DropdownMenuItem
                              onSelect={() =>
                                setPending({
                                  kind: "offering",
                                  offering: o,
                                  change: { paused: !o.paused_at },
                                  title: o.paused_at ? "Resume the offering" : "Pause the offering",
                                })
                              }
                            >
                              {o.paused_at ? "Resume" : "Pause"}
                            </DropdownMenuItem>
                            {/* Sync paused it (gone upstream): an explicit pause takes
                                it over, so a later sighting no longer resumes it. */}
                            {o.paused_at && o.paused_reason !== "admin" && (
                              <DropdownMenuItem
                                onSelect={() =>
                                  setPending({
                                    kind: "offering",
                                    offering: o,
                                    change: { paused: true },
                                    title: "Keep the offering paused",
                                  })
                                }
                              >
                                Keep paused
                              </DropdownMenuItem>
                            )}
                            <DropdownMenuItem
                              onSelect={() =>
                                setPending({
                                  kind: "offering",
                                  offering: o,
                                  change: { active: !o.active },
                                  title: o.active ? "Deactivate the offering" : "Activate the offering",
                                })
                              }
                            >
                              {o.active ? "Deactivate" : "Activate"}
                            </DropdownMenuItem>
                          </DropdownMenuContent>
                        </DropdownMenu>
                      </TableCell>
                    </TableRow>
                  );
                })
              )}
            </TableBody>
          </Table>
        </div>
      </section>

      <SellPriceHistory history={history} offerings={offerings} />

      {pending?.kind === "lifecycle" && (
        <ReasonDialog
          open
          onOpenChange={(o) => !o && close()}
          title={`${pending.action.label}: ${model.public_id}`}
          description={pending.action.description}
          confirmLabel={pending.action.label}
          destructive={pending.action.to === "retired"}
          onConfirm={(reason) => changeLifecycle(pending.action, reason)}
        />
      )}
      {pending?.kind === "edit" && (
        <EditAttributesDialog
          model={model}
          onOpenChange={(o) => !o && close()}
          onSaved={(m) => {
            applyModel(m);
            toast.success("Model updated");
          }}
        />
      )}
      {pending?.kind === "default-price" && (
        <SellPriceDialog
          open
          onOpenChange={(o) => !o && close()}
          modelId={model.id}
          target={pending.target}
          onSaved={async () => {
            toast.success("Default sell price saved");
            await refresh(model.id);
          }}
        />
      )}
      {pending?.kind === "override" && (
        <SellPriceDialog
          open
          onOpenChange={(o) => !o && close()}
          modelId={model.id}
          offering={pending.offering}
          target={pending.target}
          onSaved={async () => {
            toast.success("Override saved");
            await refresh(model.id);
          }}
        />
      )}
      {pending?.kind === "close-override" && (
        <ReasonDialog
          open
          onOpenChange={(o) => !o && close()}
          title="Remove the override"
          description={`${pending.offering.provider_name} · ${pending.offering.upstream_model_id} goes back to the default sell price.`}
          confirmLabel="Remove override"
          onConfirm={(reason) => closeOverride(pending.offering, reason)}
        />
      )}
      {pending?.kind === "offering" && (
        <ReasonDialog
          open
          onOpenChange={(o) => !o && close()}
          title={pending.title}
          description={`${pending.offering.provider_name} · ${pending.offering.upstream_model_id}. A live model keeps at least one eligible offering; the server refuses a change that would leave none.`}
          confirmLabel="Confirm"
          onConfirm={(reason) => updateOffering(pending.offering, pending.change, reason)}
        />
      )}
      {pending?.kind === "order" && (
        <OfferingOrderDialog
          modelId={model.id}
          offerings={offerings}
          onOpenChange={(o) => !o && close()}
          onSaved={(res) => {
            applyOfferings(model.id, res.offerings);
            toast.success("Offering order saved");
          }}
        />
      )}
      {pending?.kind === "map" && (
        <MapOfferingDialog
          model={model}
          offerings={offerings}
          initialDiscoveredId={mapDiscoveredId}
          onOpenChange={(o) => !o && close()}
          onMapped={async (_offering, remapped) => {
            toast.success(remapped ? "Offering remapped" : "Offering mapped");
            await refresh(model.id);
          }}
        />
      )}
      {pending?.kind === "costs" && (
        <CostHistoryDialog
          offering={pending.offering}
          onOpenChange={(o) => !o && close()}
          onChanged={() => refresh(model.id)}
        />
      )}
    </div>
  );
}

function SellPriceHistory({
  history,
  offerings,
}: {
  history: CatalogSellPriceHistory | null;
  offerings: CatalogOffering[];
}) {
  if (!history) return null;
  const name = new Map(offerings.map((o) => [o.id, `${o.provider_name} · ${o.upstream_model_id}`] as const));
  const rows = [
    ...history.default.map((v) => ({ v, scope: "Default" })),
    ...history.overrides.flatMap((o) =>
      o.versions.map((v) => ({ v, scope: `Override: ${name.get(o.offering_id) ?? `offering ${o.offering_id}`}` })),
    ),
  ].sort((a, b) => b.v.effective_from.localeCompare(a.v.effective_from));

  return (
    <section className="space-y-3">
      <h2 className="text-lg font-semibold">Sell-price history</h2>
      <div className="overflow-hidden rounded-lg border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Applies to</TableHead>
              <TableHead>Price</TableHead>
              <TableHead>From</TableHead>
              <TableHead>Until</TableHead>
              <TableHead>Reason</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.length === 0 ? (
              <TableRow>
                <TableCell colSpan={5} className="py-6 text-center text-muted-foreground">
                  No sell price yet.
                </TableCell>
              </TableRow>
            ) : (
              rows.map(({ v, scope }) => (
                <TableRow key={v.id}>
                  <TableCell className="text-xs">
                    {scope} {v.open && <Badge className="ml-1">open</Badge>}
                  </TableCell>
                  <TableCell className="text-xs">{summarisePrice(v.price)}</TableCell>
                  <TableCell className="text-xs">{new Date(v.effective_from).toLocaleString()}</TableCell>
                  <TableCell className="text-xs">
                    {v.superseded_at ? new Date(v.superseded_at).toLocaleString() : "—"}
                  </TableCell>
                  <TableCell className="text-xs">{v.reason || "—"}</TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </section>
  );
}

function EditAttributesDialog({
  model,
  onOpenChange,
  onSaved,
}: {
  model: CatalogModel;
  onOpenChange: (open: boolean) => void;
  onSaved: (model: CatalogModel) => void;
}) {
  // The model as the editor opened it: the PATCH carries only the fields the
  // operator changed from it, so a refresh arriving meanwhile never turns
  // another administrator's save into a field this editor sends back.
  const [opened, setOpened] = useState<CatalogModel>(model);
  const [draft, setDraft] = useState<AttributesDraft>(() => attributesDraftFromModel(model));
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const { value, errors } = attributesFromDraft(draft, opened);
  const unchanged = Object.keys(value).length === 0;
  // Fields the operator edited that another administrator also changed since
  // the editor opened: saving would overwrite theirs, so it waits for a reload.
  const conflicts = attributesConflicts(value, opened, model);

  function reload() {
    setOpened(model);
    setDraft(attributesDraftFromModel(model));
    setError(null);
  }

  async function save() {
    setBusy(true);
    setError(null);
    try {
      onSaved(await catalogAdminService.updateModel(model.id, { ...value, reason: reason.trim() }));
      onOpenChange(false);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog open onOpenChange={(next) => !busy && onOpenChange(next)}>
      <DialogContent className="sm:max-w-2xl max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Edit {model.public_id}</DialogTitle>
          <DialogDescription>Changes apply to every offering of the model.</DialogDescription>
        </DialogHeader>
        <ModelAttributesFields draft={draft} onChange={setDraft} publicIdLocked={model.lifecycle !== "draft"} />
        <ReasonInput value={reason} onChange={setReason} id="edit-model-reason" />
        {errors.length > 0 && (
          <ul className="list-disc pl-5 text-sm text-destructive">
            {errors.map((e) => (
              <li key={e}>{e}</li>
            ))}
          </ul>
        )}
        {conflicts.length > 0 && (
          <div className="space-y-2 rounded-md border border-destructive/50 p-3 text-sm" role="alert">
            <p className="text-destructive">
              Another administrator changed {conflicts.map((c) => c.replaceAll("_", " ")).join(", ")} while this editor
              was open. Reload to start from their values; your other edits are discarded.
            </p>
            <Button variant="outline" size="sm" onClick={reload} disabled={busy}>
              Reload
            </Button>
          </div>
        )}
        {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={busy}>
            Cancel
          </Button>
          <Button
            onClick={() => void save()}
            disabled={busy || unchanged || conflicts.length > 0 || errors.length > 0 || reason.trim() === ""}
          >
            {busy && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            Save
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
