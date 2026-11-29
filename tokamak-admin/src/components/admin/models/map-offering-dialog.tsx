import { useEffect, useState } from "react";
import { Loader2, Search } from "lucide-react";
import {
  Button,
  Checkbox,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
} from "@tokamak/ui";

import { catalogAdminService } from "@/services/admin-service";
import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import { errorText, providerLabel, summarisePrice } from "./catalog-model";
import { ReasonInput } from "./reason-dialog";

// Maps a discovered upstream model onto this model: as a new offering, placed
// last in the order, or onto an existing offering of the model on the same
// provider, whose upstream id it replaces (a provider renamed the model; the
// offering keeps its position, prices and state). In inbox sync mode this is
// how an upstream model becomes an offering; in the default (legacy) sync
// mode sync still adds offerings itself.
export function MapOfferingDialog({
  model,
  offerings,
  initialDiscoveredId,
  onOpenChange,
  onMapped,
}: {
  model: CatalogModel;
  // The model's offerings: the remap targets on the selected row's provider.
  offerings: CatalogOffering[];
  initialDiscoveredId?: number;
  onOpenChange: (open: boolean) => void;
  onMapped: (offering: CatalogOffering, remapped: boolean) => Promise<void> | void;
}) {
  const [rows, setRows] = useState<CatalogDiscoveredModel[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState<number | null>(initialDiscoveredId ?? null);
  const [active, setActive] = useState(false);
  // "new", or the existing offering chosen for the remap, as it was when
  // chosen. The choice is kept as made: once a refresh drops that offering or
  // changes its upstream id, it is marked gone and stays so (even if the
  // offering comes back) until the operator chooses again; it never turns
  // into a create.
  const [target, setTarget] = useState<"new" | { id: number; upstream: string; gone?: true }>("new");
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const providerNames = useCatalogAdminStore((s) => s.providerNames);
  const resolveProviderNames = useCatalogAdminStore((s) => s.resolveProviderNames);

  useEffect(() => {
    let cancelled = false;
    catalogAdminService
      .listDiscovery({ view: "new" })
      .then((res) => {
        if (cancelled) return;
        setRows(res.data ?? []);
        void resolveProviderNames((res.data ?? []).map((r) => r.provider_id));
      })
      .catch((err: unknown) => {
        if (!cancelled) setLoadError(errorText(err, "Failed to load discovered models"));
      });
    return () => {
      cancelled = true;
    };
  }, [resolveProviderNames]);

  const q = query.trim().toLowerCase();
  const visible = (rows ?? []).filter(
    (r) =>
      !q ||
      r.upstream_model_id.toLowerCase().includes(q) ||
      (r.suggested_model_public_id ?? "").toLowerCase().includes(q) ||
      providerLabel(r.provider_id, providerNames).toLowerCase().includes(q),
  );

  const selectedRow = (rows ?? []).find((r) => r.id === selected) ?? null;
  // An existing offering can take the row's upstream id only on its provider.
  const remapTargets = selectedRow ? offerings.filter((o) => o.provider_id === selectedRow.provider_id) : [];
  const remapTo = target === "new" ? null : target.id;
  const targetListed =
    target !== "new" && remapTargets.some((o) => o.id === target.id && o.upstream_model_id === target.upstream);
  // Marked during render, so the mark is kept on the next refresh too.
  if (target !== "new" && !target.gone && !targetListed) setTarget({ ...target, gone: true });
  const goneTarget = target !== "new" && (target.gone || !targetListed) ? target : null;
  const remapGone = goneTarget !== null;

  function select(id: number) {
    setSelected(id);
    setTarget("new");
  }

  async function save() {
    if (selected === null || remapGone) return;
    setBusy(true);
    setError(null);
    try {
      const offering = await catalogAdminService.mapOffering(model.id, {
        discovered_model_id: selected,
        reason: reason.trim(),
        ...(remapTo !== null ? { offering_id: remapTo, active: false } : { active }),
      });
      await onMapped(offering, remapTo !== null);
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
          <DialogTitle>Map an offering to {model.public_id}</DialogTitle>
          <DialogDescription>
            Pick a model a provider listed and that no model offers yet. A new offering is placed last in the
            order; when the provider renamed a model this one already offers, map the row onto that offering instead.
          </DialogDescription>
        </DialogHeader>

        <div className="relative">
          <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            className="pl-9"
            placeholder="Filter by upstream id, suggestion or provider"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </div>

        {loadError && <p className="text-sm text-destructive">{loadError}</p>}
        {rows === null && !loadError ? (
          <div className="flex justify-center py-6">
            <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" />
          </div>
        ) : (
          <div className="max-h-72 space-y-1 overflow-y-auto" role="radiogroup" aria-label="Discovered models">
            {visible.length === 0 ? (
              <p className="py-4 text-center text-sm text-muted-foreground">No unmapped discovered model matches.</p>
            ) : (
              visible.map((r) => (
                <label
                  key={r.id}
                  className={`flex cursor-pointer items-start gap-3 rounded-md border px-3 py-2 text-sm ${
                    selected === r.id ? "border-primary bg-primary/5" : ""
                  }`}
                >
                  <input
                    type="radio"
                    name="discovered"
                    className="mt-1"
                    checked={selected === r.id}
                    onChange={() => select(r.id)}
                  />
                  <span className="min-w-0 flex-1">
                    <span className="block font-medium">
                      {providerLabel(r.provider_id, providerNames)} · <code className="text-xs">{r.upstream_model_id}</code>
                    </span>
                    <span className="block text-xs text-muted-foreground">
                      Reported cost: {summarisePrice(r.reported_price)}
                      {r.suggested_model_public_id && ` · suggested ${r.suggested_model_public_id}`}
                    </span>
                  </span>
                </label>
              ))
            )}
          </div>
        )}

        {selectedRow && (remapTargets.length > 0 || remapGone) && (
          <fieldset className="space-y-1 text-sm">
            <legend className="mb-1 font-medium">Map it as</legend>
            <label className="flex cursor-pointer items-center gap-2">
              <input type="radio" name="map-target" checked={target === "new"} onChange={() => setTarget("new")} />
              A new offering
            </label>
            {remapTargets.map((o) => (
              <label key={o.id} className="flex cursor-pointer items-center gap-2">
                <input
                  type="radio"
                  name="map-target"
                  checked={!remapGone && remapTo === o.id}
                  onChange={() => setTarget({ id: o.id, upstream: o.upstream_model_id })}
                />
                <span>
                  The new upstream id of the existing offering{" "}
                  <code className="text-xs">{o.upstream_model_id}</code>
                </span>
              </label>
            ))}
            {goneTarget && (
              <p className="text-destructive" role="alert">
                The offering you chose, <code className="text-xs">{goneTarget.upstream}</code>, is no longer available
                on this provider. Choose again: a new offering or another existing one.
              </p>
            )}
          </fieldset>
        )}
        {remapTo === null ? (
          <>
            <div className="flex items-center gap-2">
              <Checkbox id="map-active" checked={active} onCheckedChange={(c) => setActive(c === true)} />
              <Label htmlFor="map-active">Active from the start</Label>
            </div>
            <p className="text-xs text-muted-foreground">
              On a live model an active offering must already resolve to a sell price (the model default or an
              override); the server refuses otherwise.
            </p>
          </>
        ) : (
          <p className="text-xs text-muted-foreground">
            The offering forwards to {selectedRow?.upstream_model_id} from now on and keeps its position, prices
            and active state. The rows that named its old upstream id are unmapped.
          </p>
        )}
        <ReasonInput value={reason} onChange={setReason} id="map-reason" />
        {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={busy}>
            Cancel
          </Button>
          <Button
            onClick={() => void save()}
            disabled={busy || selected === null || remapGone || reason.trim() === ""}
          >
            {busy && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            {remapTo === null ? "Map offering" : "Remap offering"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
