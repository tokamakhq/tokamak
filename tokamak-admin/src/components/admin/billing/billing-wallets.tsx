import { useState } from "react";
import { RefreshCw, Search, ShieldAlert, ShieldOff, ToggleLeft } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";
import {
  ACTIVATION_STATES,
  billingAdminService,
  type ActivationState,
  type OpsWallet,
  providerCustomers,
} from "@/services/billing-admin-service";
import { age, CapNotice, Gate, money, ReasonDialog, StateBadge, useBillingResource, when } from "./shared";

// Every wallet on the platform, and the two operator verbs that act on one:
// change its activation state (the per-org SHADOW/ENFORCED ladder from the
// activation runbook) and override a freeze. Both go through ReasonDialog.

const ANY = "__any__";

export function BillingWallets() {
  const [stateFilter, setStateFilter] = useState<string>(ANY);
  const [frozenOnly, setFrozenOnly] = useState(false);
  const [search, setSearch] = useState("");
  const [applied, setApplied] = useState("");
  const [selected, setSelected] = useState<string | null>(null);

  const [state, reload] = useBillingResource(
    () =>
      billingAdminService.wallets({
        activation_state: stateFilter === ANY ? undefined : stateFilter,
        frozen: frozenOnly,
        q: applied || undefined,
        limit: 200,
      }),
    [stateFilter, frozenOnly, applied],
  );

  return (
    <div className="space-y-6">
      <PageHeader
        title="Wallets"
        description="One wallet per organization: balances, activation state, freezes and auto top-up."
        actions={
          <Button variant="outline" onClick={reload}>
            <RefreshCw className="w-4 h-4 mr-2" />
            Refresh
          </Button>
        }
      />

      <div className="flex flex-wrap items-end gap-3">
        <form
          className="relative max-w-sm flex-1"
          onSubmit={(e) => {
            e.preventDefault();
            setApplied(search.trim());
          }}
        >
          <Search className="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-muted-foreground" />
          <Input
            className="pl-9"
            placeholder="Search by organization name or org_… id, then Enter"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            aria-label="Search wallets"
          />
        </form>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">Activation state</Label>
          <Select value={stateFilter} onValueChange={setStateFilter}>
            <SelectTrigger className="w-[170px]" aria-label="Filter by activation state">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ANY}>Any state</SelectItem>
              {ACTIVATION_STATES.map((s) => (
                <SelectItem key={s} value={s}>
                  {s}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <label className="flex items-center gap-2 pb-2 text-sm">
          <Switch checked={frozenOnly} onCheckedChange={setFrozenOnly} aria-label="Frozen only" />
          Frozen only
        </label>
      </div>

      <Gate state={state} what="wallets" onRetry={reload} />

      {state.kind === "ready" ? (
        <>
          <p className="text-sm text-muted-foreground">
            {state.data.count} wallet{state.data.count === 1 ? "" : "s"} · as of {when(state.data.as_of)}
          </p>
          <div className="rounded-lg border overflow-x-auto">
            <CapNotice count={state.data.count} cap={200} />
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Organization</TableHead>
                  <TableHead>State</TableHead>
                  <TableHead className="text-right">Available</TableHead>
                  <TableHead className="text-right">Ledger</TableHead>
                  <TableHead className="text-right">Debt</TableHead>
                  <TableHead className="text-right">Purchased</TableHead>
                  <TableHead>Auto top-up</TableHead>
                  <TableHead>Updated</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {state.data.wallets.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={8} className="text-center text-muted-foreground">
                      No wallets match.
                    </TableCell>
                  </TableRow>
                ) : (
                  state.data.wallets.map((w) => (
                    <TableRow
                      key={w.billing_subject_id}
                      className="cursor-pointer hover:bg-muted/50"
                      onClick={() => setSelected(w.billing_subject_id)}
                    >
                      <TableCell>
                        <div className="flex items-center gap-2">
                          {w.frozen ? <ShieldAlert className="h-4 w-4 text-destructive" aria-label="Frozen" /> : null}
                          <div>
                            <div className="font-medium">{w.display_name || <span className="text-muted-foreground">unnamed</span>}</div>
                            <div className="font-mono text-xs text-muted-foreground">{w.billing_subject_id}</div>
                          </div>
                        </div>
                      </TableCell>
                      <TableCell>
                        <StateBadge state={w.activation_state} />
                      </TableCell>
                      <TableCell className="text-right tabular-nums font-medium">{money(w.available)}</TableCell>
                      <TableCell className="text-right tabular-nums">{money(w.ledger_balance)}</TableCell>
                      <TableCell className={`text-right tabular-nums ${Number(w.outstanding_debt) > 0 ? "text-destructive" : ""}`}>
                        {money(w.outstanding_debt)}
                      </TableCell>
                      <TableCell className="text-right tabular-nums">{money(w.purchased_principal)}</TableCell>
                      <TableCell className="text-sm">
                        {w.auto_topup_enabled ? (
                          <span>
                            below {money(w.auto_topup_threshold)} → buy {money(w.auto_topup_amount)}
                          </span>
                        ) : (
                          <span className="text-muted-foreground">off</span>
                        )}
                      </TableCell>
                      <TableCell className="text-sm text-muted-foreground">{when(w.updated_at)}</TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          </div>
        </>
      ) : null}

      <WalletDetailDialog subject={selected} onClose={() => setSelected(null)} onChanged={reload} />
    </div>
  );
}

function WalletDetailDialog({ subject, onClose, onChanged }: { subject: string | null; onClose: () => void; onChanged: () => void }) {
  const [detail, reloadDetail] = useBillingResource(
    () => (subject ? billingAdminService.wallet(subject) : Promise.reject(new Error("no subject"))),
    [subject],
  );
  const [activationOpen, setActivationOpen] = useState(false);
  const [freezeOpen, setFreezeOpen] = useState(false);
  const [nextState, setNextState] = useState<ActivationState>("SHADOW");
  const [effectiveAt, setEffectiveAt] = useState("");
  const [force, setForce] = useState(false);

  if (!subject) return null;
  const w: OpsWallet | null = detail.kind === "ready" ? detail.data.wallet : null;

  return (
    <Dialog open={!!subject} onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-3xl">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-3">
            {w?.display_name || subject}
            {w ? <StateBadge state={w.activation_state} /> : null}
            {w?.frozen ? <StateBadge state="FROZEN" /> : null}
          </DialogTitle>
          <DialogDescription className="font-mono text-xs">{subject}</DialogDescription>
        </DialogHeader>

        <Gate state={detail} what="the wallet" onRetry={reloadDetail} />

        {detail.kind === "ready" && w ? (
          <div className="space-y-6">
            <dl className="grid grid-cols-2 gap-x-6 gap-y-2 text-sm sm:grid-cols-4">
              <Fact label="Available" value={money(w.available)} strong />
              <Fact label="Ledger balance" value={money(w.ledger_balance)} />
              <Fact label="Reserved (authorizations)" value={money(w.reserved_authorizations)} />
              <Fact label="Reserved (refunds)" value={money(w.reserved_refunds)} />
              <Fact label="Outstanding debt" value={money(w.outstanding_debt)} />
              <Fact label="Purchased to date" value={money(w.purchased_principal)} />
              <Fact label="Settled spend" value={money(w.lifetime_settled_spend)} />
              <Fact label="Balance version" value={String(w.version)} />
              <Fact label="Activation effective" value={when(w.activation_effective_at)} />
              <Fact label="Auto top-up" value={w.auto_topup_enabled ? `below ${money(w.auto_topup_threshold)} → ${money(w.auto_topup_amount)}` : "off"} />
              <Fact
                label="Provider customer"
                value={providerCustomers(w).map(([p, id]) => `${p}: ${id}`).join(", ") || "—"}
                mono
              />
              <Fact label="Frozen" value={w.frozen ? `${when(w.frozen_at)} — ${w.frozen_reason || "no reason recorded"}` : "no"} />
            </dl>

            <div className="flex flex-wrap gap-2">
              <Button
                variant="outline"
                onClick={() => {
                  setNextState((w.activation_state as ActivationState) || "SHADOW");
                  setEffectiveAt("");
                  setForce(false);
                  setActivationOpen(true);
                }}
              >
                <ToggleLeft className="w-4 h-4 mr-2" />
                Change activation state
              </Button>
              {w.frozen ? (
                <Button variant="outline" onClick={() => setFreezeOpen(true)}>
                  <ShieldOff className="w-4 h-4 mr-2" />
                  Override freeze
                </Button>
              ) : null}
            </div>

            {detail.data.freeze_holds && detail.data.freeze_holds.length > 0 ? (
              <section className="space-y-2">
                <h3 className="text-sm font-semibold">Active freeze holds</h3>
                <div className="rounded-lg border overflow-x-auto">
                  <Table>
                    <TableHeader>
                      <TableRow>
                        <TableHead>Kind</TableHead>
                        <TableHead>Reason</TableHead>
                        <TableHead>Placed</TableHead>
                        <TableHead>By</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {detail.data.freeze_holds.map((h) => (
                        <TableRow key={h.hold_id}>
                          <TableCell className="font-mono text-xs">{h.kind}</TableCell>
                          <TableCell>{h.reason}</TableCell>
                          <TableCell className="text-sm text-muted-foreground">
                            {when(h.placed_at)} ({age(h.age_seconds)} ago)
                          </TableCell>
                          <TableCell className="font-mono text-xs">{h.actor || "—"}</TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                </div>
              </section>
            ) : null}

            <section className="space-y-2">
              <h3 className="text-sm font-semibold">Recent deposits</h3>
              <div className="rounded-lg border overflow-x-auto">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Created</TableHead>
                      <TableHead>Status</TableHead>
                      <TableHead className="text-right">Credited</TableHead>
                      <TableHead>Kind</TableHead>
                      <TableHead>Deposit</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {!detail.data.recent_deposits || detail.data.recent_deposits.length === 0 ? (
                      <TableRow>
                        <TableCell colSpan={5} className="text-center text-muted-foreground">
                          No deposits.
                        </TableCell>
                      </TableRow>
                    ) : (
                      detail.data.recent_deposits.map((d) => (
                        <TableRow key={d.deposit_id}>
                          <TableCell className="text-sm">{when(d.created_at)}</TableCell>
                          <TableCell>
                            <StateBadge state={d.payment_status} />
                          </TableCell>
                          <TableCell className="text-right tabular-nums">{money(d.credited_principal)}</TableCell>
                          <TableCell className="text-sm">{d.deposit_kind}</TableCell>
                          <TableCell className="font-mono text-xs">{d.deposit_id}</TableCell>
                        </TableRow>
                      ))
                    )}
                  </TableBody>
                </Table>
              </div>
            </section>
          </div>
        ) : null}

        <ReasonDialog
          open={activationOpen}
          onOpenChange={setActivationOpen}
          title="Change activation state"
          description="MODE on core is the ceiling; this sets the organization's own state under it. Enrolment into SHADOW or ENFORCED takes effect from the cutoff, and usage before it is never charged."
          confirmLabel="Apply"
          destructive={nextState === "ENFORCED" || nextState === "PAUSED_CLOSED"}
          onConfirm={async (reason) => {
            await billingAdminService.setActivation(subject, {
              state: nextState,
              effective_at: effectiveAt ? new Date(effectiveAt).toISOString() : undefined,
              force: force || undefined,
              reason,
            });
            toast.success(`Activation set to ${nextState}`);
            reloadDetail();
            onChanged();
          }}
        >
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-2">
              <Label>New state</Label>
              <Select value={nextState} onValueChange={(v) => setNextState(v as ActivationState)}>
                <SelectTrigger aria-label="New activation state">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {ACTIVATION_STATES.map((s) => (
                    <SelectItem key={s} value={s}>
                      {s}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-2">
              <Label htmlFor="effective-at">Effective at (optional)</Label>
              <Input id="effective-at" type="datetime-local" value={effectiveAt} onChange={(e) => setEffectiveAt(e.target.value)} />
            </div>
          </div>
          <label className="flex items-center gap-2 text-sm">
            <Switch checked={force} onCheckedChange={setForce} aria-label="Force" />
            Force, even if the ladder would refuse this transition
          </label>
        </ReasonDialog>

        <ReasonDialog
          open={freezeOpen}
          onOpenChange={setFreezeOpen}
          title="Override the freeze"
          description="Releases every active hold on this wallet. A frozen wallet is frozen because a dispute or reversal is unresolved; overriding it lets spend resume before that is settled."
          confirmLabel="Release holds"
          destructive
          onConfirm={async (reason) => {
            await billingAdminService.overrideFreeze(subject, { reason });
            toast.success("Freeze overridden");
            reloadDetail();
            onChanged();
          }}
        />
      </DialogContent>
    </Dialog>
  );
}

function Fact({ label, value, strong, mono }: { label: string; value: string; strong?: boolean; mono?: boolean }) {
  return (
    <div>
      <dt className="text-xs uppercase tracking-wide text-muted-foreground">{label}</dt>
      <dd className={`${strong ? "font-semibold" : ""} ${mono ? "font-mono text-xs" : "tabular-nums"}`}>{value}</dd>
    </div>
  );
}
