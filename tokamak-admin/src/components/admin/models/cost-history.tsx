import { useEffect, useState } from "react";
import { Loader2 } from "lucide-react";
import {
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@tokamak/ui";

import { catalogAdminService } from "@/services/admin-service";
import {
  COST_EDITS_DISABLED_REASON,
  COST_EDITS_ENABLED,
  errorText,
  emptyPriceDraft,
  pricingFromDraft,
  summarisePrice,
  type PriceDraftRow,
} from "./catalog-model";
import { PriceEditor } from "./price-editor";
import { ReasonInput } from "./reason-dialog";

function when(iso: string | null): string {
  return iso ? new Date(iso).toLocaleString() : "—";
}

// What an offering costs us, version by version, newest first. Costs come
// from the provider's sync (synced), from before versioning (legacy) or from
// an admin (manual); a manual cost wins over a synced one, which wins over a
// legacy one. Manual costs can only be written once the platform prices from
// offerings; until then the controls are disabled with the reason (the server
// would refuse them with 409).
export function CostHistoryDialog({
  offering,
  onOpenChange,
  onChanged,
}: {
  offering: CatalogOffering;
  onOpenChange: (open: boolean) => void;
  onChanged: () => Promise<void> | void;
}) {
  const [versions, setVersions] = useState<CatalogCostVersion[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [rows, setRows] = useState<PriceDraftRow[]>(emptyPriceDraft);
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState<"add" | "revert" | null>(null);
  const [error, setError] = useState<string | null>(null);

  async function load() {
    try {
      const res = await catalogAdminService.listCosts(offering.id);
      setVersions(res.data ?? []);
      setLoadError(null);
    } catch (err) {
      setLoadError(errorText(err, "Failed to load the cost history"));
    }
  }

  useEffect(() => {
    // Initial fetch; state changes happen after the await.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [offering.id]);

  const { pricing, errors } = pricingFromDraft(rows);

  async function run(kind: "add" | "revert") {
    setBusy(kind);
    setError(null);
    try {
      if (kind === "add") {
        await catalogAdminService.appendManualCost(offering.id, { price: pricing, reason: reason.trim() });
      } else {
        await catalogAdminService.revertCostToSynced(offering.id, reason.trim());
      }
      setReason("");
      await load();
      await onChanged();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(null);
    }
  }

  return (
    <Dialog open onOpenChange={(next) => busy === null && onOpenChange(next)}>
      <DialogContent className="sm:max-w-3xl max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>
            Cost history · {offering.provider_name} · {offering.upstream_model_id}
          </DialogTitle>
          <DialogDescription>
            In effect: {summarisePrice(offering.cost.price)} ({offering.cost.source}).
          </DialogDescription>
        </DialogHeader>

        {loadError && <p className="text-sm text-destructive">{loadError}</p>}
        {versions === null && !loadError ? (
          <div className="flex justify-center py-6">
            <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" />
          </div>
        ) : (
          versions && (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Source</TableHead>
                  <TableHead>Price</TableHead>
                  <TableHead>From</TableHead>
                  <TableHead>Until</TableHead>
                  <TableHead>Reason</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {versions.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={5} className="text-center text-muted-foreground">
                      No cost recorded.
                    </TableCell>
                  </TableRow>
                ) : (
                  versions.map((v) => (
                    <TableRow key={v.id}>
                      <TableCell>
                        <Badge variant={v.open ? "default" : "outline"}>{v.source}</Badge>
                      </TableCell>
                      <TableCell className="text-xs">{summarisePrice(v.price)}</TableCell>
                      <TableCell className="text-xs">{when(v.effective_from)}</TableCell>
                      <TableCell className="text-xs">{v.open ? "open" : when(v.superseded_at)}</TableCell>
                      <TableCell className="text-xs">{v.reason || "—"}</TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          )
        )}

        <div className="space-y-3 border-t pt-4">
          <p className="text-sm font-medium">Set a manual cost</p>
          {!COST_EDITS_ENABLED && <p className="text-sm text-muted-foreground">{COST_EDITS_DISABLED_REASON}</p>}
          <PriceEditor rows={rows} onChange={setRows} idPrefix={`cost-${offering.id}`} />
          <ReasonInput value={reason} onChange={setReason} id="cost-reason" />
          {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
          <div className="flex flex-wrap gap-2">
            <Button
              onClick={() => void run("add")}
              disabled={!COST_EDITS_ENABLED || busy !== null || errors.length > 0 || reason.trim() === ""}
            >
              {busy === "add" && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
              Save manual cost
            </Button>
            {offering.cost.source === "manual" && (
              <Button
                variant="outline"
                onClick={() => void run("revert")}
                disabled={!COST_EDITS_ENABLED || busy !== null || reason.trim() === ""}
              >
                {busy === "revert" && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
                Go back to the synced cost
              </Button>
            )}
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
