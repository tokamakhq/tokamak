import { RefreshCw } from "lucide-react";
import { Badge, Button, PageHeader, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@tokamak/ui";
import { billingAdminService } from "@/services/billing-admin-service";
import { Gate, minor, useBillingResource, when } from "./shared";

// The fee schedules as they stand. Read-only on purpose: the table is guarded
// by immutability and no-overlap triggers, and a successor row is a data
// change finance makes, not a button. What this page gives an operator is
// certainty about what a purchase is being quoted right now.

export function BillingFeeSchedules() {
  const [state, reload] = useBillingResource(() => billingAdminService.feeSchedules(), []);
  return (
    <div className="space-y-6">
      <PageHeader
        title="Fee schedules"
        description="What a purchase is quoted: the processing rate, its floor, and the principal bounds. The active row prices every deposit today."
        actions={
          <Button variant="outline" onClick={reload}>
            <RefreshCw className="w-4 h-4 mr-2" />
            Refresh
          </Button>
        }
      />
      <Gate state={state} what="fee schedules" onRetry={reload} />
      {state.kind === "ready" ? (
        <>
          <div className="rounded-lg border overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Schedule</TableHead>
                  <TableHead>Currency</TableHead>
                  <TableHead>Applies to</TableHead>
                  <TableHead className="text-right">Rate</TableHead>
                  <TableHead className="text-right">Minimum fee</TableHead>
                  <TableHead className="text-right">Principal range</TableHead>
                  <TableHead>Rounding</TableHead>
                  <TableHead>Effective</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {state.data.fee_schedules.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={8} className="text-center text-destructive">
                      No fee schedule exists. Every purchase is being refused until one is seeded.
                    </TableCell>
                  </TableRow>
                ) : (
                  state.data.fee_schedules.map((f) => (
                    <TableRow key={`${f.fee_schedule_id}-${f.version}`}>
                      <TableCell>
                        <div className="flex items-center gap-2">
                          <span className="font-mono text-xs">{f.fee_schedule_id}</span>
                          <span className="text-xs text-muted-foreground">v{f.version}</span>
                          {f.active ? (
                            <Badge variant="outline" className="border-success/40 bg-success/10 text-success text-[11px]">
                              active
                            </Badge>
                          ) : null}
                        </div>
                        {f.notes ? <div className="text-xs text-muted-foreground max-w-md">{f.notes}</div> : null}
                      </TableCell>
                      <TableCell>{f.currency}</TableCell>
                      <TableCell>{f.applies_to}</TableCell>
                      <TableCell className="text-right tabular-nums">{ratePercent(f.percentage_rate)}</TableCell>
                      <TableCell className="text-right tabular-nums">{minor(f.min_fee_minor, f.currency, f.minor_unit_scale)}</TableCell>
                      <TableCell className="text-right tabular-nums">
                        {minor(f.min_principal_minor, f.currency, f.minor_unit_scale)} – {minor(f.max_principal_minor, f.currency, f.minor_unit_scale)}
                      </TableCell>
                      <TableCell className="text-sm">
                        {f.rounding_mode}
                        {f.collects_tax ? " · collects tax" : ""}
                      </TableCell>
                      <TableCell className="text-sm text-muted-foreground">
                        from {isEpoch(f.effective_from) ? "the beginning" : when(f.effective_from)}
                        {f.effective_to ? <> until {when(f.effective_to)}</> : null}
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          </div>
          <p className="text-xs text-muted-foreground max-w-prose">
            Schedules are immutable once written and may not overlap; a change in pricing is a new row whose start is the old row&apos;s end.
            That is a finance change made by migration, not from this page.
          </p>
        </>
      ) : null}
    </div>
  );
}

/** "0.055000" → "5.5%" */
export function ratePercent(raw: string): string {
  const n = Number(raw);
  if (!Number.isFinite(n)) return raw;
  return `${(n * 100).toLocaleString(undefined, { maximumFractionDigits: 3 })}%`;
}

function isEpoch(iso: string): boolean {
  const t = new Date(iso).getTime();
  return Number.isFinite(t) && t <= 0;
}
