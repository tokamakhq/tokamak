import { useState } from "react";
import { RefreshCw } from "lucide-react";
import {
  Button,
  PageHeader,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  toast,
} from "@tokamak/ui";
import { billingAdminService, type Dispute } from "@/services/billing-admin-service";
import { Gate, ReasonDialog, StateBadge, age, money, useBillingResource, when } from "./shared";

// Money going back out: refund orders billing is settling, and disputes the
// card network opened. A dispute freezes the wallet until it is resolved; the
// close verb here is the manual resolution.

export function BillingRefunds() {
  const [tab, setTab] = useState<"refunds" | "disputes">("refunds");
  return (
    <div className="space-y-6">
      <PageHeader title="Refunds & disputes" description="Money going back out, and the chargebacks that freeze a wallet until they are settled." />
      <Tabs value={tab} onValueChange={(v) => setTab(v as "refunds" | "disputes")}>
        <TabsList aria-label="Refunds and disputes">
          <TabsTrigger value="refunds">Refund orders</TabsTrigger>
          <TabsTrigger value="disputes">Disputes</TabsTrigger>
        </TabsList>
        <TabsContent value="refunds" className="pt-4">
          <RefundOrders />
        </TabsContent>
        <TabsContent value="disputes" className="pt-4">
          <Disputes />
        </TabsContent>
      </Tabs>
    </div>
  );
}

function RefundOrders() {
  const [inFlight, setInFlight] = useState(true);
  const [state, reload] = useBillingResource(() => billingAdminService.refundOrders({ in_flight: inFlight }), [inFlight]);
  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between">
        <label className="flex items-center gap-2 text-sm">
          <Switch checked={inFlight} onCheckedChange={setInFlight} aria-label="In flight only" />
          In flight only
        </label>
        <Button variant="outline" size="sm" onClick={reload}>
          <RefreshCw className="w-4 h-4 mr-2" />
          Refresh
        </Button>
      </div>
      <Gate state={state} what="refund orders" onRetry={reload} />
      {state.kind === "ready" ? (
        <div className="rounded-lg border overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Refund order</TableHead>
                <TableHead>Deposit</TableHead>
                <TableHead>Organization</TableHead>
                <TableHead>State</TableHead>
                <TableHead className="text-right">Amount</TableHead>
                <TableHead>Filed by</TableHead>
                <TableHead>Reason</TableHead>
                <TableHead>Age</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {state.data.refund_orders.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={8} className="text-center text-muted-foreground">
                    No refund orders{inFlight ? " in flight" : ""}.
                  </TableCell>
                </TableRow>
              ) : (
                state.data.refund_orders.map((r) => (
                  <TableRow key={r.refund_order_id}>
                    <TableCell className="font-mono text-xs">{r.refund_order_id}</TableCell>
                    <TableCell className="font-mono text-xs">{r.deposit_id}</TableCell>
                    <TableCell className="font-mono text-xs">{r.billing_subject_id}</TableCell>
                    <TableCell>
                      <StateBadge state={r.state} />
                      {r.failure_reason ? <div className="text-xs text-destructive">{r.failure_reason}</div> : null}
                      {r.provider_refund_status ? <div className="text-xs text-muted-foreground">{r.provider || "provider"}: {r.provider_refund_status}</div> : null}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{money(r.amount, r.currency)}</TableCell>
                    <TableCell className="text-xs">
                      {r.on_behalf_of ? <div>{r.on_behalf_of}</div> : null}
                      <div className="font-mono text-muted-foreground">{r.actor}</div>
                    </TableCell>
                    <TableCell className="max-w-[240px] truncate text-sm" title={r.reason}>
                      {r.reason}
                    </TableCell>
                    <TableCell className="tabular-nums">{age(r.age_seconds)}</TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </div>
      ) : null}
    </div>
  );
}

function Disputes() {
  const [state, reload] = useBillingResource(() => billingAdminService.disputes({ limit: 200 }), []);
  const [closing, setClosing] = useState<Dispute | null>(null);
  return (
    <div className="space-y-4">
      <div className="flex items-center justify-end">
        <Button variant="outline" size="sm" onClick={reload}>
          <RefreshCw className="w-4 h-4 mr-2" />
          Refresh
        </Button>
      </div>
      <Gate state={state} what="disputes" onRetry={reload} />
      {state.kind === "ready" ? (
        <div className="rounded-lg border overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Dispute</TableHead>
                <TableHead>Organization</TableHead>
                <TableHead>State</TableHead>
                <TableHead className="text-right">Amount</TableHead>
                <TableHead className="text-right">Debited</TableHead>
                <TableHead className="text-right">Platform loss</TableHead>
                <TableHead>Opened</TableHead>
                <TableHead>Evidence due</TableHead>
                <TableHead>Wallet</TableHead>
                <TableHead className="text-right">Action</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {state.data.disputes.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={10} className="text-center text-muted-foreground">
                    No disputes.
                  </TableCell>
                </TableRow>
              ) : (
                state.data.disputes.map((d) => (
                  <TableRow key={d.dispute_id}>
                    <TableCell>
                      <div className="font-mono text-xs">{d.dispute_id}</div>
                      <div className="text-xs text-muted-foreground">
                        {d.reason || d.provider_status}
                        {!d.livemode ? " · test" : ""}
                      </div>
                    </TableCell>
                    <TableCell className="font-mono text-xs">{d.billing_subject_id}</TableCell>
                    <TableCell>
                      <StateBadge state={d.state} />
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{money(d.amount)}</TableCell>
                    <TableCell className="text-right tabular-nums">{money(d.debited_amount)}</TableCell>
                    <TableCell className={`text-right tabular-nums ${Number(d.platform_loss_amount) > 0 ? "text-destructive" : ""}`}>
                      {money(d.platform_loss_amount)}
                    </TableCell>
                    <TableCell className="text-sm text-muted-foreground">
                      {when(d.opened_at)} <span className="tabular-nums">({age(d.age_seconds)})</span>
                    </TableCell>
                    <TableCell className="text-sm">{when(d.evidence_due_at)}</TableCell>
                    <TableCell className="text-xs">
                      {d.wallet_frozen ? <span className="text-destructive">frozen · {d.active_freeze_holds} hold(s)</span> : <span className="text-muted-foreground">not frozen</span>}
                      {Number(d.outstanding_debt) > 0 ? <div className="text-destructive">debt {money(d.outstanding_debt)}</div> : null}
                    </TableCell>
                    <TableCell className="text-right">
                      {!d.closed_at ? (
                        <Button size="sm" variant="outline" onClick={() => setClosing(d)}>
                          Close
                        </Button>
                      ) : null}
                    </TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </div>
      ) : null}

      <ReasonDialog
        open={!!closing}
        onOpenChange={(o) => !o && setClosing(null)}
        title="Close this dispute by hand"
        description="Marks the dispute resolved in billing and releases the holds it placed. Use it when the card network's final decision has been confirmed outside the webhook flow."
        confirmLabel="Close dispute"
        destructive
        onConfirm={async (reason) => {
          if (!closing) return;
          await billingAdminService.closeDispute(closing.dispute_id, { reason });
          toast.success("Dispute closed");
          reload();
        }}
      />
    </div>
  );
}
