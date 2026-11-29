import { useEffect, useMemo, useState } from "react";
import { Check } from "lucide-react";
import {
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
  toast,
} from "@tokamak/ui";
import { formatCurrency, formatInt } from "@tokamak/analytics";

import { byokService, type ByokPrice, type ModelPriceRow, type PricePreviewQuery } from "@/services/byok-service";
import { useDebounce } from "@/hooks/use-debounce";
import { organizationBudgetService } from "@/services/usage-limits-service";
import { errorMessage, useByokAccess, useByokLoad } from "./byok-hooks";
import { PRICE_LINES, draftPrice, initialDraft, isPriceText, kindMeta, modelTail, pctToBps, type PriceDraft, type PriceDraftSource } from "./byok-model";
import { ModelCell, ProviderLogo, RadioCard } from "./byok-ui";

/** Edit one model's internal price (mock 08): list, an exact discount, or custom per-line rates. */
export function PriceEditDialog({ row, onOpenChange, onSaved }: { row: ModelPriceRow | null; onOpenChange: (open: boolean) => void; onSaved: () => void }) {
  return (
    <Dialog open={row !== null} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[680px]" data-testid="byok-price-dialog">
        {row && <PriceEditor key={row.model_public_id} row={row} onCancel={() => onOpenChange(false)} onSaved={onSaved} />}
      </DialogContent>
    </Dialog>
  );
}

/** The preview query a valid draft maps to; null for list (nothing to preview) or an invalid draft. */
function previewQuery(model: string, draft: PriceDraft, price: ByokPrice | null): PricePreviewQuery | null {
  if (draft.source === "list" || !price) return null;
  if (draft.source === "discount") {
    const bps = pctToBps(draft.discountPct);
    return bps === null ? null : { model, source: "discount", discount_bps: bps };
  }
  return { model, source: "custom", ...price };
}

function PriceEditor({ row, onCancel, onSaved }: { row: ModelPriceRow; onCancel: () => void; onSaved: () => void }) {
  const affected = useAffectedBudgets(row.model_public_id);
  const [draft, setDraft] = useState<PriceDraft>(() => initialDraft(row));
  const [saving, setSaving] = useState(false);
  const price = draftPrice(draft, row.list);
  const query = useMemo(() => previewQuery(row.model_public_id, draft, price), [row.model_public_id, draft, price]);
  const debounced = useDebounce(query ? JSON.stringify(query) : null, 300);
  const preview = useByokLoad(debounced, () => byokService.previewPrice(JSON.parse(debounced!) as PricePreviewQuery));
  const kind = row.served_by[0]?.kind;
  const setSource = (source: PriceDraftSource) => setDraft((d) => ({ ...d, source }));
  const setLine = (key: keyof ByokPrice, value: string) => setDraft((d) => ({ ...d, custom: { ...d.custom, [key]: value } }));

  const save = async () => {
    setSaving(true);
    try {
      if (draft.source === "list") {
        await byokService.revertModelPrice(row.model_public_id);
      } else if (draft.source === "discount") {
        await byokService.setModelPrice({ model_public_id: row.model_public_id, source: "discount", discount_bps: pctToBps(draft.discountPct)! });
      } else {
        await byokService.setModelPrice({ model_public_id: row.model_public_id, source: "custom", ...draft.custom });
      }
      toast.success(`Internal price saved for ${modelTail(row.model_public_id)}`);
      onSaved();
    } catch (err) {
      toast.error(errorMessage(err, "The price could not be saved."));
    } finally {
      setSaving(false);
    }
  };
  const revert = async () => {
    setSaving(true);
    try {
      await byokService.revertModelPrice(row.model_public_id);
      toast.success(`${modelTail(row.model_public_id)} is back on Tokamak's list price`);
      onSaved();
    } catch (err) {
      toast.error(errorMessage(err, "The price could not be reverted."));
    } finally {
      setSaving(false);
    }
  };
  const unchanged = draft.source === "list" && row.source === "list";

  return (
    <div className="grid min-w-0 gap-4">
      <DialogHeader>
        <DialogTitle>Edit internal price</DialogTitle>
        <DialogDescription>Applies to new requests served by your keys.</DialogDescription>
      </DialogHeader>
      <div className="flex items-center gap-3 rounded-lg border p-3">
        {kind && <ProviderLogo kind={kind} />}
        <ModelCell
          name={modelTail(row.model_public_id)}
          sub={`${row.model_public_id}${row.served_by.length ? ` · served by ${row.served_by.map((s) => s.alias).join(", ")}` : ""}`}
        />
      </div>
      <fieldset>
        <legend className="mb-1.5 text-xs font-medium">Price source</legend>
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
          <RadioCard name="byok-price-source" value="list" checked={draft.source === "list"} disabled={!row.list} onSelect={() => setSource("list")} title="Tokamak list" description="Follow Tokamak's price, including future changes." />
          <RadioCard name="byok-price-source" value="discount" checked={draft.source === "discount"} disabled={!row.list} onSelect={() => setSource("discount")} title="Discount %" description="Exact percentage off every line." data-testid="byok-price-source-discount" />
          <RadioCard name="byok-price-source" value="custom" checked={draft.source === "custom"} onSelect={() => setSource("custom")} title="Custom rates" description="Enter your contract rate per line." data-testid="byok-price-source-custom" />
        </div>
      </fieldset>
      {draft.source === "discount" && (
        <div className="space-y-1.5">
          <Label htmlFor="byok-discount" className="text-xs">Discount</Label>
          <div className="flex flex-wrap items-center gap-3">
            <div className="flex w-[120px] items-center gap-1">
              <Input id="byok-discount" inputMode="decimal" value={draft.discountPct} onChange={(e) => setDraft((d) => ({ ...d, discountPct: e.target.value }))} aria-invalid={pctToBps(draft.discountPct) === null} />
              <span className="text-sm text-muted-foreground">%</span>
            </div>
            <p className="text-xs text-muted-foreground">
              Stored as exact per-line prices{row.version ? ` (current version ${row.version})` : ""}, so a later list change does not move history.
            </p>
          </div>
        </div>
      )}
      <div className="space-y-2" data-testid="byok-price-lines">
        <div className="grid grid-cols-[110px_minmax(0,1fr)_minmax(0,1fr)] gap-3 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
          <span>Line</span>
          <span>Tokamak list</span>
          <span>Your price</span>
        </div>
        {PRICE_LINES.map(({ key, label }) => {
          const yours = draft.source === "custom" ? draft.custom[key] : (price?.[key] ?? "");
          return (
            <div key={key} className="grid grid-cols-[110px_minmax(0,1fr)_minmax(0,1fr)] items-center gap-3">
              <span className="text-sm">{label}</span>
              <RateInput value={row.list?.[key] ?? ""} readOnly label={`Tokamak list ${label}`} />
              <RateInput
                value={yours}
                readOnly={draft.source !== "custom"}
                invalid={draft.source === "custom" && !isPriceText(draft.custom[key])}
                onChange={(v) => setLine(key, v)}
                label={`Your ${label} price`}
              />
            </div>
          );
        })}
        {draft.source === "custom" && (
          <p className="text-xs text-muted-foreground">Up to three decimals: prices are stored to $0.001 per 1M tokens.</p>
        )}
      </div>
      <div className="rounded-lg border bg-muted/20 p-3" data-testid="byok-price-preview">
        <p className="mb-1.5 text-xs font-semibold uppercase tracking-wide text-muted-foreground">Preview · last 7 days on this model</p>
        {draft.source === "list" ? (
          <p className="text-[13px] text-muted-foreground">Requests your keys serve are priced at Tokamak's list price. Tokamak still charges $0.00 for them.</p>
        ) : !query ? (
          <p className="text-[13px] text-muted-foreground">Enter a valid {draft.source === "discount" ? "discount between 0 and 100%" : "rate for every line"} to preview.</p>
        ) : preview.error ? (
          <p className="text-[13px] text-destructive">{errorMessage(preview.error, "The preview could not be loaded.")}</p>
        ) : !preview.data || debounced !== JSON.stringify(query) ? (
          <p role="status" className="text-[13px] text-muted-foreground">Calculating…</p>
        ) : (
          <dl className="grid grid-cols-[150px_1fr] gap-x-4 gap-y-1.5 text-[13px]">
            <dt className="text-muted-foreground">Requests</dt>
            <dd>{formatInt(preview.data.requests_7d)} via your key</dd>
            <dt className="text-muted-foreground">At list price</dt>
            <dd>{formatCurrency(preview.data.list_value_usd)}</dd>
            <dt className="text-muted-foreground">At your price</dt>
            <dd>
              <b>{formatCurrency(preview.data.at_price_usd)}</b> ({formatDelta(preview.data.at_price_usd, preview.data.list_value_usd)})
            </dd>
            <dt className="text-muted-foreground">Charged by Tokamak</dt>
            <dd>$0.00</dd>
            {affected !== null && (
              <>
                <dt className="text-muted-foreground">Budgets affected</dt>
                <dd data-testid="byok-price-budgets">{affected.length > 0 ? affected.join(" · ") : "None"}</dd>
              </>
            )}
          </dl>
        )}
      </div>
      <DialogFooter className="sm:justify-between">
        <div>
          {row.source !== "list" && (
            <Button variant="outline" disabled={saving} onClick={() => void revert()} data-testid="byok-price-revert">Revert to list</Button>
          )}
        </div>
        <div className="flex items-center gap-2">
          <Button variant="ghost" onClick={onCancel}>Cancel</Button>
          <Button disabled={saving || unchanged || (draft.source !== "list" && !price)} onClick={() => void save()} data-testid="byok-price-save">
            <Check aria-hidden /> {saving ? "Saving…" : "Save price"}
          </Button>
        </div>
      </DialogFooter>
    </div>
  );
}

function formatDelta(at: string, list: string): string {
  const d = Number(at) - Number(list);
  if (!Number.isFinite(d) || d === 0) return "no change";
  return `${d < 0 ? "−" : "+"}${formatCurrency(Math.abs(d))}`;
}

// The organization's budgets a new internal price moves: they count this
// model's key-served traffic at the internal price. null when they cannot be
// read (no budget permission) — the preview then says nothing about budgets.
function useAffectedBudgets(modelId: string): string[] | null {
  const access = useByokAccess();
  const [names, setNames] = useState<string[] | null>(null);
  useEffect(() => {
    if (!access.orgId) return;
    let cancelled = false;
    organizationBudgetService(access.orgId)
      .getWorkspace?.()
      .then((ws) => {
        if (cancelled) return;
        const label = (p: UsageLimitPolicy) =>
          p.description?.trim() || ws.targets.find((t) => t.scope_kind === p.scope_kind && t.id === p.scope_id)?.name || `${p.scope_kind} budget`;
        setNames(
          ws.policies
            .filter((p) => p.enabled && p.limit_usd != null && !p.exclude_org_key && !p.provider && (!p.model || p.model === modelId || p.model === modelTail(modelId)))
            .map((p) => `${label(p)} (${formatCurrency(p.limit_usd ?? 0)})`),
        );
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, [access.orgId, modelId]);
  return names;
}

function RateInput({ value, readOnly, invalid, onChange, label }: { value: string; readOnly?: boolean; invalid?: boolean; onChange?: (v: string) => void; label: string }) {
  return (
    <div className={`flex h-9 min-w-0 items-center gap-1 rounded-md border px-3 text-sm ${readOnly ? "bg-muted/30 text-muted-foreground" : "bg-background"} ${invalid ? "border-destructive" : ""}`}>
      <span className="text-xs text-muted-foreground">$</span>
      <input
        aria-label={label}
        className="w-0 min-w-0 flex-1 bg-transparent tabular-nums outline-none"
        inputMode="decimal"
        value={value}
        readOnly={readOnly}
        aria-invalid={invalid}
        onChange={(e) => onChange?.(e.target.value)}
      />
      <span className="text-xs text-muted-foreground">/ 1M</span>
    </div>
  );
}

/** One discount for every model a kind's keys serve (or every kind). */
export function BulkDiscountDialog({ open, kinds, onOpenChange, onApplied }: { open: boolean; kinds: string[]; onOpenChange: (open: boolean) => void; onApplied: () => void }) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md" data-testid="byok-bulk-dialog">
        {open && <BulkForm kinds={kinds} onCancel={() => onOpenChange(false)} onApplied={onApplied} />}
      </DialogContent>
    </Dialog>
  );
}

function BulkForm({ kinds, onCancel, onApplied }: { kinds: string[]; onCancel: () => void; onApplied: () => void }) {
  const [kind, setKind] = useState("all");
  const [pct, setPct] = useState("20");
  const [saving, setSaving] = useState(false);
  const bps = pctToBps(pct);
  const apply = async () => {
    if (bps === null) return;
    setSaving(true);
    try {
      await byokService.bulkDiscount(bps, kind === "all" ? undefined : kind);
      toast.success(`${pct.trim()}% discount applied`);
      onApplied();
    } catch (err) {
      toast.error(errorMessage(err, "The discount could not be applied."));
    } finally {
      setSaving(false);
    }
  };
  return (
    <form
      className="grid gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        void apply();
      }}
    >
      <DialogHeader>
        <DialogTitle>Bulk discount</DialogTitle>
        <DialogDescription>Sets an exact discount on list price for every model your {kind === "all" ? "" : `${kindMeta(kind).label} `}keys serve. It applies to new requests only.</DialogDescription>
      </DialogHeader>
      <div className="grid gap-1.5">
        <Label className="text-xs">Provider</Label>
        <Select value={kind} onValueChange={setKind}>
          <SelectTrigger aria-label="Provider"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All providers</SelectItem>
            {kinds.map((k) => <SelectItem key={k} value={k}>{kindMeta(k).label}</SelectItem>)}
          </SelectContent>
        </Select>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="byok-bulk-pct" className="text-xs">Discount</Label>
        <div className="flex w-[140px] items-center gap-1">
          <Input id="byok-bulk-pct" inputMode="decimal" value={pct} onChange={(e) => setPct(e.target.value)} aria-invalid={bps === null} />
          <span className="text-sm text-muted-foreground">%</span>
        </div>
        {bps === null && <p className="text-xs text-destructive">Enter a percentage between 0 and 100, with at most two decimals.</p>}
      </div>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCancel}>Cancel</Button>
        <Button type="submit" disabled={saving || bps === null}>{saving ? "Applying…" : "Apply discount"}</Button>
      </DialogFooter>
    </form>
  );
}
