import { useRef, useState } from "react";
import { Loader2, Plus, Trash2 } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";

import { catalogAdminService } from "@/services/admin-service";
import {
  createLatestRequest,
  errorText,
  PRICE_UNITS,
  emptyPriceDraft,
  priceDraftFromPricing,
  pricingFromDraft,
  readSellPriceTarget,
  previewExclusionNotes,
  previewHeadline,
  previewRatedAny,
  saveSellPrice,
  saveUnlinkedOfferingPrice,
  STALE_SELL_PRICE_NOTE,
  STALE_UPSTREAM_PRICE_NOTE,
  summarisePrice,
  unitBasis,
  unitLabel,
  type PriceDraftRow,
  type SellPriceTarget,
  unratedUnitsNote,
} from "./catalog-model";
import { ReasonInput } from "./reason-dialog";

// The draft rows an editor opened on price starts from.
function draftRowsFrom(price: CatalogPricing | null): PriceDraftRow[] {
  return price?.lines?.length ? priceDraftFromPricing(price) : emptyPriceDraft();
}

// Edits a price line by line. Amounts are typed in USD (per 1M for the
// per-1K units, per occurrence for the flat ones) and converted to micro-USD
// exactly, never through a float.
export function PriceEditor({
  rows,
  onChange,
  idPrefix,
}: {
  rows: PriceDraftRow[];
  onChange: (rows: PriceDraftRow[]) => void;
  idPrefix: string;
}) {
  const unused = PRICE_UNITS.filter((u) => !rows.some((r) => r.unit === u));

  return (
    <div className="space-y-2">
      {rows.map((row, i) => (
        <div key={`${row.unit}-${i}`} className="flex items-center gap-2">
          <Select
            value={row.unit}
            onValueChange={(unit) =>
              onChange(rows.map((r, j) => (j === i ? { ...r, unit: unit as PriceDraftRow["unit"] } : r)))
            }
          >
            <SelectTrigger className="w-48" aria-label={`Unit of line ${i + 1}`}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {PRICE_UNITS.map((u) => (
                <SelectItem key={u} value={u}>
                  {unitLabel(u)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Input
            id={`${idPrefix}-amount-${i}`}
            aria-label={`${unitLabel(row.unit)} amount`}
            inputMode="decimal"
            className="w-32"
            value={row.amount}
            placeholder="0.00"
            onChange={(e) => onChange(rows.map((r, j) => (j === i ? { ...r, amount: e.target.value } : r)))}
          />
          <span className="w-32 text-xs text-muted-foreground">{unitBasis(row.unit)}</span>
          <Button
            variant="ghost"
            size="icon"
            aria-label={`Remove ${unitLabel(row.unit)}`}
            onClick={() => onChange(rows.filter((_, j) => j !== i))}
          >
            <Trash2 className="h-4 w-4" />
          </Button>
        </div>
      ))}
      {unused.length > 0 && (
        <Button
          variant="outline"
          size="sm"
          onClick={() => onChange([...rows, { unit: unused[0], amount: "" }])}
        >
          <Plus className="mr-2 h-4 w-4" />
          Add a line
        </Button>
      )}
    </div>
  );
}

// The outcome of a price preview. A preview that re-rated no request says so
// instead of showing $0 totals, and every request left out of the totals is
// counted below them.
export function PreviewResult({ preview }: { preview: CatalogPricePreview }) {
  const rated = previewRatedAny(preview);
  const exclusions = previewExclusionNotes(preview);
  return (
    <div className="rounded-md border bg-muted/30 p-3 text-sm">
      {rated ? (
        <>
          <p className="font-medium">
            {previewHeadline(preview.difference_usd, preview.unrated_units)}
          </p>
          <dl className="mt-2 grid grid-cols-2 gap-x-4 gap-y-1 text-muted-foreground">
            <dt>Requests</dt>
            <dd>{preview.requests.toLocaleString()}</dd>
            <dt>Organizations</dt>
            <dd>{preview.organizations.toLocaleString()}</dd>
            <dt>Settled charges</dt>
            <dd>
              ${preview.charged_usd} ({preview.settled_requests.toLocaleString()} of{" "}
              {preview.requests.toLocaleString()} requests)
            </dd>
            <dt>Unsettled estimates (not charged)</dt>
            <dd>${preview.unsettled_estimate_usd}</dd>
            <dt>At the current price</dt>
            <dd>${preview.current_usd}</dd>
            <dt>At the proposed price</dt>
            <dd>${preview.proposed_usd}</dd>
          </dl>
        </>
      ) : (
        <p className="font-medium">
          No re-rateable usage in the last 30 days: the preview cannot show what this price would change.
        </p>
      )}
      {preview.fallback_share > 0 && (
        <p className="mt-2 text-xs text-muted-foreground">
          {(preview.fallback_share * 100).toFixed(1)}% of these requests carry no routing decision and were
          matched by model and provider name.
        </p>
      )}
      {preview.ambiguous_fallback_rows > 0 && (
        <p className="mt-2 text-xs text-muted-foreground">
          Approximate: {preview.ambiguous_fallback_rows.toLocaleString()}{" "}
          {preview.ambiguous_fallback_rows === 1 ? "request carries" : "requests carry"} no routing decision
          and came from a provider serving this model at more than one price, so{" "}
          {preview.ambiguous_fallback_rows === 1 ? "it is" : "they are"} left out of these totals.
        </p>
      )}
      {exclusions.map((note) => (
        <p key={note} className="mt-2 text-xs text-muted-foreground">
          {note}
        </p>
      ))}
      {unratedUnitsNote(preview.unrated_units) && (
        <p className="mt-2 text-xs text-muted-foreground">
          {unratedUnitsNote(preview.unrated_units)}
        </p>
      )}
    </div>
  );
}

interface SellPriceDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  modelId: number;
  // Absent: the model default. Present: that offering's override.
  offering?: CatalogOffering;
  // The price the draft starts from and the id of that open sell version
  // (0: none open). The dialog keeps the target it was opened with, so a
  // refresh of the parent's data while it is open moves neither; the save is
  // conditional on that version: if another administrator has published a
  // newer one meanwhile, it is refused, not superseded. Only the editor's own
  // reload replaces it.
  target: SellPriceTarget;
  onSaved: () => Promise<void> | void;
}

// Sets a model's default sell price or one offering's override. The preview
// re-rates the affected offerings' last 30 days of usage at the proposed
// price before anything is written. The write is conditional on the version
// the editor opened on, or last reloaded.
export function SellPriceDialog({
  open,
  onOpenChange,
  modelId,
  offering: openedOffering,
  target: openedTarget,
  onSaved,
}: SellPriceDialogProps) {
  // Pinned on open: the draft and the expected version come from one read.
  // A stale save's reload replaces both from one read of the editor's own
  // scope; the page's store never does.
  const [{ current, openVersionId, upstreamModelId }, setTarget] = useState(openedTarget);
  const [offering, setOffering] = useState(openedOffering);
  // The edited scope no longer exists: only closing is left.
  const [gone, setGone] = useState(false);
  const [rows, setRows] = useState<PriceDraftRow[]>(() => draftRowsFrom(current));
  const [reason, setReason] = useState("");
  const [preview, setPreview] = useState<CatalogPricePreview | null>(null);
  const [busy, setBusy] = useState<"preview" | "save" | "reload" | null>(null);
  // Set when the save was refused because a newer version was published
  // after the editor opened: saving again is blocked until it is reloaded.
  const [stale, setStale] = useState<false | "price" | "upstream">(false);
  const [error, setError] = useState<string | null>(null);

  const { pricing, errors } = pricingFromDraft(rows);
  const scope = offering ? { offering_id: offering.id } : {};

  // A preview answers for the draft it was asked about. Editing the draft
  // supersedes a pending one, so its late response is dropped rather than
  // shown (and saved against) under a different price.
  const previewRequest = useRef(createLatestRequest());

  function change(next: PriceDraftRow[]) {
    previewRequest.current.invalidate();
    setRows(next);
    setPreview(null);
    setError(null);
    setBusy((b) => (b === "preview" ? null : b));
  }

  async function runPreview() {
    const token = previewRequest.current.begin();
    setBusy("preview");
    setError(null);
    try {
      const result = await catalogAdminService.previewSellPrice(modelId, { ...scope, price: pricing });
      if (previewRequest.current.isCurrent(token)) setPreview(result);
    } catch (err) {
      if (previewRequest.current.isCurrent(token)) setError(errorText(err));
    } finally {
      if (previewRequest.current.isCurrent(token)) setBusy(null);
    }
  }

  async function save() {
    setBusy("save");
    setError(null);
    try {
      const outcome = await saveSellPrice(catalogAdminService, modelId, {
        ...scope,
        price: pricing,
        reason: reason.trim(),
        openVersionId,
        upstreamModelId,
      });
      if (outcome.kind === "saved") {
        await onSaved();
        onOpenChange(false);
      } else if (outcome.kind === "stale") {
        // The preview was of a change to a tariff that is no longer open.
        previewRequest.current.invalidate();
        setPreview(null);
        setStale(outcome.upstream ? "upstream" : "price");
      } else {
        setError(outcome.message);
      }
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(null);
    }
  }

  // After a stale save: reads the current version of this editor's own scope
  // and refills the draft in place, so the operator previews and saves again.
  // It never closes the editor.
  async function reload() {
    setBusy("reload");
    setError(null);
    try {
      const found = await readSellPriceTarget(catalogAdminService, modelId, offering?.id);
      if (found.kind === "gone") {
        setGone(true);
        return;
      }
      previewRequest.current.invalidate();
      setTarget(found.target);
      if (found.offering) setOffering(found.offering);
      setRows(draftRowsFrom(found.target.current));
      setPreview(null);
      setStale(false);
    } catch {
      setError("Could not load the current price, so nothing was reloaded. Try again.");
    } finally {
      setBusy(null);
    }
  }

  if (gone) {
    return (
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent className="sm:max-w-2xl" showCloseButton={false}>
          <DialogHeader>
            <DialogTitle>{offering ? "Set an override sell price" : "Set the default sell price"}</DialogTitle>
            <DialogDescription role="alert">
              {offering
                ? `This offering is no longer available on this model (${offering.provider_name} · ${offering.upstream_model_id}), so there is no override to reload. Nothing was saved.`
                : "This model is no longer available, so there is no default price to reload. Nothing was saved."}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => onOpenChange(false)}>
              Close
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  return (
    <Dialog open={open} onOpenChange={(next) => busy === null && onOpenChange(next)}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{offering ? "Set an override sell price" : "Set the default sell price"}</DialogTitle>
          <DialogDescription>
            {offering
              ? `Only ${offering.provider_name} · ${offering.upstream_model_id} sells at this price; the other offerings keep the default.`
              : "Every offering without an override sells at this price."}{" "}
            A new version starts now; the one it replaces stays in the history. Now: {summarisePrice(current)}.
          </DialogDescription>
        </DialogHeader>
        <PriceEditor rows={rows} onChange={change} idPrefix={offering ? `override-${offering.id}` : "default"} />
        {errors.length > 0 && rows.some((r) => r.amount !== "") && (
          <ul className="list-disc pl-5 text-sm text-destructive">
            {errors.map((e) => (
              <li key={e}>{e}</li>
            ))}
          </ul>
        )}
        {preview && <PreviewResult preview={preview} />}
        <ReasonInput value={reason} onChange={setReason} id="sell-price-reason" />
        {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
        {stale && (
          <StaleSellPriceNotice upstream={stale === "upstream"} busy={busy === "reload"} onReload={() => void reload()} />
        )}
        <DialogFooter>
          {/* A preview while stale would re-rate a change to a tariff that is
              no longer open. */}
          <Button
            variant="outline"
            onClick={() => void runPreview()}
            disabled={busy !== null || stale !== false || errors.length > 0}
          >
            {busy === "preview" && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            Preview the effect
          </Button>
          <Button
            onClick={() => void save()}
            disabled={busy !== null || stale !== false || errors.length > 0 || reason.trim() === ""}
          >
            {busy === "save" && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            Save price
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// Shown when a sell-price save was refused because another administrator
// published a newer version after the editor opened: nothing was saved, and
// the operator reloads and re-previews before saving again.
export function StaleSellPriceNotice({
  upstream = false,
  busy,
  onReload,
}: {
  upstream?: boolean;
  busy: boolean;
  onReload: () => void;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2 text-sm text-destructive" role="alert">
      <span>{upstream ? STALE_UPSTREAM_PRICE_NOTE : STALE_SELL_PRICE_NOTE}</span>
      <Button variant="outline" size="sm" onClick={onReload} disabled={busy}>
        {busy && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
        Reload the current price
      </Button>
    </div>
  );
}

interface UnlinkedPriceDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  // The offering's numeric id and its price as the list read it.
  offeringId: number;
  label: string;
  price: CatalogPricing;
  // The upstream id the offering forwarded to when the list was read.
  upstreamModelId: string;
  onSaved: () => Promise<void> | void;
  // As SellPriceDialog's: rejects unless this offering's current price was
  // fetched.
  onReload: () => Promise<void> | void;
}

// Sets the price of an offering no model is linked to, such as a routing
// name too long for a model id, which inference still routes and charges.
// It has no sell versions: the save is conditional on the price the dialog
// opened on, and refused, not applied, when another administrator changed it
// meanwhile.
export function UnlinkedPriceDialog({
  open,
  onOpenChange,
  offeringId,
  label,
  price,
  upstreamModelId,
  onSaved,
  onReload,
}: UnlinkedPriceDialogProps) {
  // Pinned on open, like SellPriceDialog's target: the price and the
  // upstream id the draft was made for.
  const [opened] = useState<CatalogPricing>(() => ({ lines: price.lines ?? [] }));
  const [openedUpstream] = useState(upstreamModelId);
  const [rows, setRows] = useState<PriceDraftRow[]>(() => draftRowsFrom(opened));
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState<"save" | "reload" | null>(null);
  const [stale, setStale] = useState<false | "price" | "upstream">(false);
  const [error, setError] = useState<string | null>(null);
  const { pricing, errors } = pricingFromDraft(rows);

  async function save() {
    setBusy("save");
    setError(null);
    try {
      const outcome = await saveUnlinkedOfferingPrice(catalogAdminService, offeringId, {
        opened,
        upstreamModelId: openedUpstream,
        price: pricing,
        reason: reason.trim(),
      });
      if (outcome.kind === "saved") {
        await onSaved();
        onOpenChange(false);
      } else if (outcome.kind === "stale") {
        setStale(outcome.upstream ? "upstream" : "price");
      } else {
        setError(outcome.message);
      }
    } finally {
      setBusy(null);
    }
  }

  async function reload() {
    setBusy("reload");
    setError(null);
    try {
      await onReload();
      onOpenChange(false);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(null);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => busy === null && onOpenChange(next)}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Set the price of an offering with no model</DialogTitle>
          <DialogDescription>
            {label} is linked to no model, so it has no sell price versions, but requests are still routed to it
            and charged this price. The server refuses a price that would leave its routing name without a
            billable route. Now: {summarisePrice(opened)}.
          </DialogDescription>
        </DialogHeader>
        <PriceEditor rows={rows} onChange={(next) => { setRows(next); setError(null); }} idPrefix={`unlinked-${offeringId}`} />
        {errors.length > 0 && rows.some((r) => r.amount !== "") && (
          <ul className="list-disc pl-5 text-sm text-destructive">
            {errors.map((e) => (
              <li key={e}>{e}</li>
            ))}
          </ul>
        )}
        <ReasonInput value={reason} onChange={setReason} id="unlinked-price-reason" />
        {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
        {stale && (
          <StaleSellPriceNotice upstream={stale === "upstream"} busy={busy === "reload"} onReload={() => void reload()} />
        )}
        <DialogFooter>
          <Button
            onClick={() => void save()}
            disabled={busy !== null || stale !== false || errors.length > 0 || reason.trim() === ""}
          >
            {busy === "save" && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            Save price
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
