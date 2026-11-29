import { useState } from "react";
import { ArrowDown, ArrowUp, Loader2 } from "lucide-react";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@tokamak/ui";

import { catalogAdminService } from "@/services/admin-service";
import { errorText, isPermutation, moveOffering, orderDifference, summarisePrice } from "./catalog-model";
import { ReasonInput } from "./reason-dialog";

function firstLabel(o: CatalogOffering | null): string {
  return o ? `${o.provider_name} · ${o.upstream_model_id}` : "no eligible offering";
}

// Sets the admin's order of a model's offerings: first preferred. Once routing
// follows it, the first eligible offering serves and its sell price is what
// callers pay, so the dialog shows that price before and after the change and
// asks for a reason.
export function OfferingOrderDialog({
  modelId,
  offerings,
  onOpenChange,
  onSaved,
}: {
  modelId: number;
  // In current route order.
  offerings: CatalogOffering[];
  onOpenChange: (open: boolean) => void;
  onSaved: (result: CatalogReorderResult) => void;
}) {
  const [ids, setIds] = useState<number[]>(() => offerings.map((o) => o.id));
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const byId = new Map(offerings.map((o) => [o.id, o]));
  const diff = orderDifference(offerings, ids);

  async function save() {
    if (!isPermutation(ids, offerings)) return;
    setBusy(true);
    setError(null);
    try {
      onSaved(await catalogAdminService.reorderOfferings(modelId, ids, reason.trim()));
      onOpenChange(false);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog open onOpenChange={(next) => !busy && onOpenChange(next)}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Change the offering order</DialogTitle>
          <DialogDescription>
            First preferred; ineligible offerings are skipped. Routing does not follow this order yet: it is
            recorded now and used once routing reads it.
          </DialogDescription>
        </DialogHeader>

        <ol className="space-y-1.5">
          {ids.map((id, i) => {
            const o = byId.get(id);
            if (!o) return null;
            return (
              <li key={id} className="flex items-center gap-2 rounded-md border px-3 py-2 text-sm">
                <span className="w-6 text-muted-foreground">{i + 1}.</span>
                <span className="min-w-0 flex-1 truncate">
                  {o.provider_name} · <code className="text-xs">{o.upstream_model_id}</code>
                </span>
                {!o.eligible && <Badge variant="outline">not eligible</Badge>}
                <Button
                  variant="ghost"
                  size="icon"
                  aria-label={`Move ${o.upstream_model_id} up`}
                  disabled={i === 0}
                  onClick={() => setIds((prev) => moveOffering(prev, i, -1))}
                >
                  <ArrowUp className="h-4 w-4" />
                </Button>
                <Button
                  variant="ghost"
                  size="icon"
                  aria-label={`Move ${o.upstream_model_id} down`}
                  disabled={i === ids.length - 1}
                  onClick={() => setIds((prev) => moveOffering(prev, i, 1))}
                >
                  <ArrowDown className="h-4 w-4" />
                </Button>
              </li>
            );
          })}
        </ol>

        <div className="grid gap-2 rounded-md border bg-muted/30 p-3 text-sm sm:grid-cols-2">
          <div>
            <p className="text-xs uppercase text-muted-foreground">Serves first now</p>
            <p className="font-medium">{firstLabel(diff.before)}</p>
            <p className="text-xs text-muted-foreground">{summarisePrice(diff.before?.sell.price)}</p>
          </div>
          <div>
            <p className="text-xs uppercase text-muted-foreground">Serves first after</p>
            <p className="font-medium">{firstLabel(diff.after)}</p>
            <p className="text-xs text-muted-foreground">{summarisePrice(diff.after?.sell.price)}</p>
          </div>
        </div>
        {diff.priceChanged && (
          <Alert>
            <AlertDescription>
              The first eligible offering sells at a different price. Once routing follows this order, callers
              pay that price for this model.
            </AlertDescription>
          </Alert>
        )}

        <ReasonInput value={reason} onChange={setReason} id="order-reason" />
        {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={busy}>
            Cancel
          </Button>
          <Button onClick={() => void save()} disabled={busy || !diff.orderChanged || reason.trim() === ""}>
            {busy && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            Save order
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
