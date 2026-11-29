import { useState } from "react";
import { RefreshCw } from "lucide-react";
import {
  Button,
  Input,
  Label,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";
import { billingAdminService, type OpsDeposit } from "@/services/billing-admin-service";
import { age, CapNotice, Gate, minor, money, ReasonDialog, reconcileCandidateFor, StateBadge, useBillingResource, when } from "./shared";

// Deposits that have not reached a terminal state, oldest first — the ones an
// operator is asked about. Three verbs: re-read the provider (reconcile),
// close by hand, or refund. A PARKED deposit is the machine saying it has no
// safe automatic action left, so it is listed here on purpose.

const AGE_OPTIONS: { label: string; seconds: number }[] = [
  { label: "Any age", seconds: 0 },
  { label: "Older than 10 minutes", seconds: 600 },
  { label: "Older than 1 hour", seconds: 3600 },
  { label: "Older than 6 hours", seconds: 21600 },
  { label: "Older than 1 day", seconds: 86400 },
];

type Verb = "reconcile" | "close" | "refund";

export function BillingDeposits() {
  const [minAge, setMinAge] = useState(0);
  const [state, reload] = useBillingResource(
    () => billingAdminService.deposits({ min_age_seconds: minAge || undefined, limit: 200 }),
    [minAge],
  );
  const [action, setAction] = useState<{ verb: Verb; deposit: OpsDeposit } | null>(null);
  const [refundAmount, setRefundAmount] = useState("");
  const [sessionId, setSessionId] = useState("");
  // Which PROVIDER OBJECT the operator found: a hosted checkout session or a
  // payment intent. It follows the deposit's own anchor (a checkout deposit is
  // session-anchored, an elements or auto top-up one intent-anchored) and can be
  // changed for a deposit that recorded neither. It is an object KIND, never a
  // provider: billing selects the adapter from the deposit row (MP-4).
  const [candidateKind, setCandidateKind] = useState<"session" | "intent">("session");

  return (
    <div className="space-y-6">
      <PageHeader
        title="Deposits"
        description="Purchases that have not settled, oldest first. Parked deposits need a human; that is why they are here."
        actions={
          <div className="flex items-center gap-2">
            <Select value={String(minAge)} onValueChange={(v) => setMinAge(Number(v))}>
              <SelectTrigger className="w-[200px]" aria-label="Minimum age">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {AGE_OPTIONS.map((o) => (
                  <SelectItem key={o.seconds} value={String(o.seconds)}>
                    {o.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Button variant="outline" onClick={reload}>
              <RefreshCw className="w-4 h-4 mr-2" />
              Refresh
            </Button>
          </div>
        }
      />

      <Gate state={state} what="open deposits" onRetry={reload} />

      {state.kind === "ready" ? (
        <>
          <p className="text-sm text-muted-foreground">
            {state.data.count} open · oldest {age(state.data.oldest_age_seconds)} · as of {when(state.data.as_of)}
          </p>
          <div className="rounded-lg border overflow-x-auto">
            <CapNotice count={state.data.count} cap={200} />
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Deposit</TableHead>
                  <TableHead>Organization</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead className="text-right">Gross</TableHead>
                  <TableHead className="text-right">Credited</TableHead>
                  <TableHead>Age</TableHead>
                  <TableHead>Attempts</TableHead>
                  <TableHead>Last error</TableHead>
                  <TableHead className="text-right">Actions</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {state.data.deposits.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={9} className="text-center text-muted-foreground">
                      Nothing open. Every deposit has settled or been closed.
                    </TableCell>
                  </TableRow>
                ) : (
                  state.data.deposits.map((d) => (
                    <TableRow key={d.deposit_id} className={d.parked_at ? "bg-destructive/5" : ""}>
                      <TableCell>
                        <div className="font-mono text-xs">{d.deposit_id}</div>
                        <div className="text-xs text-muted-foreground">{d.deposit_kind}</div>
                      </TableCell>
                      <TableCell className="font-mono text-xs">{d.billing_subject_id}</TableCell>
                      <TableCell>
                        <div className="flex flex-col gap-1">
                          <StateBadge state={d.payment_status} />
                          {d.parked_at ? <span className="text-xs text-destructive">parked: {d.park_reason}</span> : null}
                          {d.needs_attention && !d.parked_at ? <span className="text-xs text-warning">needs attention</span> : null}
                        </div>
                      </TableCell>
                      <TableCell className="text-right tabular-nums">{minor(d.quote?.gross_minor, d.quote?.currency)}</TableCell>
                      <TableCell className="text-right tabular-nums">{money(d.credited_principal, d.quote?.currency)}</TableCell>
                      <TableCell className="tabular-nums">{age(d.age_seconds)}</TableCell>
                      <TableCell className="tabular-nums">{d.reconcile_attempts}</TableCell>
                      <TableCell className="max-w-[240px] truncate text-xs text-muted-foreground" title={d.last_error}>
                        {d.last_error || "—"}
                      </TableCell>
                      <TableCell className="text-right">
                        <div className="flex justify-end gap-1">
                          <Button size="sm" variant="outline" onClick={() => { const candidate = reconcileCandidateFor(d); setCandidateKind(candidate.kind); setSessionId(candidate.id); setAction({ verb: "reconcile", deposit: d }); }}>
                            Reconcile
                          </Button>
                          <Button size="sm" variant="outline" onClick={() => setAction({ verb: "close", deposit: d })}>
                            Close
                          </Button>
                          {Number(d.credited_principal) > 0 ? (
                            <Button size="sm" variant="outline" onClick={() => { setRefundAmount(""); setAction({ verb: "refund", deposit: d }); }}>
                              Refund
                            </Button>
                          ) : null}
                        </div>
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          </div>
        </>
      ) : null}

      <ReasonDialog
        open={action?.verb === "reconcile"}
        onOpenChange={(o) => !o && setAction(null)}
        title="Re-read the provider"
        description="Asks billing to fetch the payment's current state from its payment provider and apply it. This is the recovery verb for a deposit that settled past its grace window or was parked."
        confirmLabel="Reconcile"
        onConfirm={async (reason) => {
          if (!action) return;
          await billingAdminService.reconcileDeposit(action.deposit.deposit_id, {
            reason,
            ...(candidateKind === "intent"
              ? { provider_payment_id: sessionId || undefined }
              : { checkout_session_id: sessionId || undefined }),
          });
          toast.success("Reconcile requested");
          reload();
        }}
      >
        <div className="space-y-2">
          <div className="flex items-center gap-4 text-sm">
            <span className="text-muted-foreground">Object found at the provider:</span>
            <label className="flex items-center gap-1">
              <input type="radio" name="candidate-kind" checked={candidateKind === "session"} onChange={() => setCandidateKind("session")} /> checkout session
            </label>
            <label className="flex items-center gap-1">
              <input type="radio" name="candidate-kind" checked={candidateKind === "intent"} onChange={() => setCandidateKind("intent")} /> payment intent
            </label>
          </div>
          <Label htmlFor="session-id">{candidateKind === "intent" ? "Payment intent id (optional)" : "Checkout session id (optional)"}</Label>
          <Input id="session-id" value={sessionId} onChange={(e) => setSessionId(e.target.value)} placeholder={candidateKind === "intent" ? "pi_… / int_…" : "cs_…"} className="font-mono" />
          <p className="text-xs text-muted-foreground">
            For a parked deposit with no object recorded: the session or intent found at the deposit's payment provider
            {action?.deposit.provider ? ` (${action.deposit.provider})` : ""}. It is re-read through billing's own credential and must carry this
            deposit's binding. A verified unpaid intent is bound so the abandonment path can cancel it; a verified unpaid session is refused.
          </p>
        </div>
      </ReasonDialog>

      <ReasonDialog
        open={action?.verb === "close"}
        onOpenChange={(o) => !o && setAction(null)}
        title="Close this deposit"
        description="Ends the deposit without crediting. Use it for an abandoned or duplicate purchase the sweeps will never resolve. It cannot be reopened."
        confirmLabel="Close deposit"
        destructive
        onConfirm={async (reason) => {
          if (!action) return;
          await billingAdminService.closeDeposit(action.deposit.deposit_id, { reason });
          toast.success("Deposit closed");
          reload();
        }}
      />

      <ReasonDialog
        open={action?.verb === "refund"}
        onOpenChange={(o) => !o && setAction(null)}
        title="Refund this deposit"
        description={
          action ? (
            <>
              Credited {money(action.deposit.credited_principal, action.deposit.quote?.currency)}; already refunded{" "}
              {money(action.deposit.refunded_total, action.deposit.quote?.currency)}. The refund order is
              filed here and settled by billing against the deposit's payment provider
              {action.deposit.provider ? ` (${action.deposit.provider})` : ""}.
            </>
          ) : null
        }
        confirmLabel="File refund"
        destructive
        onConfirm={async (reason) => {
          if (!action) return;
          if (!refundAmount.trim() || !(Number(refundAmount) > 0)) {
            throw new Error("Enter the amount to refund.");
          }
          await billingAdminService.refundDeposit(action.deposit.deposit_id, { reason, requested_amount: refundAmount.trim() });
          toast.success("Refund order filed");
          reload();
        }}
      >
        <div className="space-y-2">
          <Label htmlFor="refund-amount">Amount to refund</Label>
          <Input id="refund-amount" inputMode="decimal" value={refundAmount} onChange={(e) => setRefundAmount(e.target.value)} placeholder="10.00" />
        </div>
      </ReasonDialog>
    </div>
  );
}
