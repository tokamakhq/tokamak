import { useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { FilePlus2, FlaskConical, MoreHorizontal, Pencil, Star, Trash2 } from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  toast,
} from "@tokamak/ui";
import { EmptyState, ErrorBanner, Panel, formatCompact } from "@tokamak/analytics";

import { cn } from "@/lib/utils";
import { errorMessage } from "@/components/capture/capture-access";
import type { GuardrailMeta, GuardrailOverview, GuardrailPolicySummary } from "@/services/guardrail-service";
import { useGuardrailStore } from "@/stores/guardrail-store";
import { ACTIONS, ACTION_CLASS, ACTION_LABEL } from "./guardrail-model";
import { ActionBadge, DailyBars, RuleChipList } from "./guardrail-ui";

// Guardrails → Policies: one card per named policy (rules as chips, 7-day
// matches, which keys it applies to), the org-wide 7-day picture and the
// presets to start from. Editing opens the policy's own page.

export function PoliciesTab({ orgId, overview, meta, onTest, onNew }: {
  orgId: number;
  overview: GuardrailOverview;
  meta: GuardrailMeta | null;
  onTest: (policyId: string) => void;
  onNew: () => void;
}) {
  const [deleting, setDeleting] = useState<GuardrailPolicySummary | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const makeDefault = useGuardrailStore((s) => s.makeDefault);
  const deletePolicy = useGuardrailStore((s) => s.deletePolicy);
  const policies = [...overview.policies].sort((a, b) => Number(b.is_default) - Number(a.is_default) || Number(b.enabled) - Number(a.enabled) || a.name.localeCompare(b.name));

  const setDefault = async (p: GuardrailPolicySummary) => {
    setBusy(p.id);
    try {
      await makeDefault(orgId, p.id);
      toast.success(`${p.name} is now the default guardrail`);
    } catch (err) {
      toast.error(errorMessage(err, "The default could not be changed."));
    } finally {
      setBusy(null);
    }
  };
  const remove = async (p: GuardrailPolicySummary) => {
    setBusy(p.id);
    try {
      await deletePolicy(orgId, p.id);
      toast.success(`Deleted ${p.name}`);
      setDeleting(null);
    } catch (err) {
      toast.error(errorMessage(err, "The guardrail could not be deleted."));
    } finally {
      setBusy(null);
    }
  };

  return (
    <>
      {overview.stats ? <WeekPanel overview={overview} /> : null}
      {policies.length === 0 ? (
        <div className="space-y-3">
          <EmptyState title="No guardrails yet" description="Create one from a preset or start blank. The first one you mark as default screens every key that has no policy of its own." />
          <div className="flex justify-center">
            <Button size="sm" onClick={onNew}><FilePlus2 aria-hidden /> New guardrail</Button>
          </div>
        </div>
      ) : (
        <div className="grid gap-4 lg:grid-cols-2">
          {policies.map((p) => (
            <PolicyCard key={p.id} policy={p} busy={busy === p.id} onTest={() => onTest(p.id)} onDefault={() => void setDefault(p)} onDelete={() => setDeleting(p)} />
          ))}
        </div>
      )}
      {meta?.presets.length ? (
        <section className="space-y-2">
          <h2 className="text-sm font-semibold">Start from a preset</h2>
          <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
            {meta.presets.map((p) => (
              <Link
                key={p.key}
                to="/admin/organization/guardrails/$policyId"
                params={{ policyId: "new" }}
                search={{ preset: p.key }}
                className="rounded-lg border border-dashed border-border p-4 transition-colors hover:bg-accent/50"
              >
                <span className="block text-sm font-semibold">{p.name}</span>
                <span className="mt-1 block text-xs text-muted-foreground">{p.description}</span>
              </Link>
            ))}
          </div>
        </section>
      ) : null}
      <AlertDialog open={deleting !== null} onOpenChange={(o) => !o && setDeleting(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {deleting?.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              {deleting?.is_default
                ? "This is the default guardrail. Keys without their own policy are no longer screened until you make another one the default."
                : deleting?.bound_keys
                  ? `${deleting.bound_keys} ${deleting.bound_keys === 1 ? "key is" : "keys are"} set to this guardrail and fall back to the default once it is gone.`
                  : "No key is set to this guardrail. Its match history stays until retention removes it."}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              disabled={busy !== null}
              onClick={(e) => {
                e.preventDefault();
                if (deleting) void remove(deleting);
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}

function WeekPanel({ overview }: { overview: GuardrailOverview }) {
  const s = overview.stats!;
  return (
    <Panel title="Last 7 days" description={`${formatCompact(s.total)} matches across every policy · ${formatCompact(s.blocked_requests)} blocked requests`} bodyClassName="space-y-3">
      <DailyBars days={s.daily} />
      <div className="flex flex-wrap gap-1.5">
        {ACTIONS.map((a) => (
          <ActionBadge key={a} action={a}>{ACTION_LABEL[a]} · {formatCompact(s.by_action[a] ?? 0)}</ActionBadge>
        ))}
      </div>
    </Panel>
  );
}

function appliesTo(p: GuardrailPolicySummary): string {
  if (!p.enabled) return p.bound_keys ? `${p.bound_keys} ${p.bound_keys === 1 ? "key gets" : "keys get"} no screening while disabled` : "Not applied to any traffic.";
  if (p.is_default) return "Every key without its own policy";
  if (p.bound_keys) return `${p.bound_keys} ${p.bound_keys === 1 ? "key" : "keys"}`;
  return "Not bound to any key";
}

function PolicyCard({ policy: p, busy, onTest, onDefault, onDelete }: {
  policy: GuardrailPolicySummary;
  busy: boolean;
  onTest: () => void;
  onDefault: () => void;
  onDelete: () => void;
}) {
  const navigate = useNavigate();
  const edit = () => void navigate({ to: "/admin/organization/guardrails/$policyId", params: { policyId: p.id } });
  return (
    <div
      className={cn("flex flex-col gap-3 rounded-xl border bg-card p-4", p.is_default && p.enabled ? "border-primary/60 ring-1 ring-primary/30" : "border-border")}
      data-testid="guardrail-card"
    >
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <button type="button" onClick={edit} className={cn("cursor-pointer truncate font-mono text-base font-semibold hover:underline", !p.enabled && "text-muted-foreground")}>
            {p.name}
          </button>
          {p.description ? <p className="mt-0.5 line-clamp-2 text-xs text-muted-foreground">{p.description}</p> : null}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {p.is_default ? <Badge variant="outline" className="border-primary/30 bg-primary/10 text-[11px] text-primary">Default</Badge> : null}
          {!p.enabled ? <Badge variant="outline" className="bg-muted text-[11px] text-muted-foreground">Disabled</Badge> : null}
          <Badge variant="outline" className="text-[11px] tabular-nums">v{p.version}</Badge>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-xs" aria-label={`Actions for ${p.name}`} disabled={busy}>
                <MoreHorizontal aria-hidden />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem onSelect={edit}><Pencil aria-hidden /> Edit</DropdownMenuItem>
              <DropdownMenuItem onSelect={onTest}><FlaskConical aria-hidden /> Test</DropdownMenuItem>
              {!p.is_default ? <DropdownMenuItem onSelect={onDefault} disabled={!p.enabled}><Star aria-hidden /> Make default</DropdownMenuItem> : null}
              <DropdownMenuSeparator />
              <DropdownMenuItem onSelect={onDelete} className="text-destructive focus:text-destructive"><Trash2 aria-hidden /> Delete</DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>
      <RuleChipList rules={p.rules} muted={!p.enabled} />
      <div className="mt-auto flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3 text-xs text-muted-foreground">
        <span className="tabular-nums">{p.enabled ? `${p.matches_7d.toLocaleString("en-US")} matches in 7 days` : "Disabled"}</span>
        <span>{appliesTo(p)}</span>
      </div>
      <div className="flex flex-wrap gap-2">
        <Button size="xs" variant="outline" onClick={edit}>Edit</Button>
        <Button size="xs" variant="outline" onClick={onTest}>Test</Button>
        {!p.is_default && p.enabled ? <Button size="xs" variant="outline" disabled={busy} onClick={onDefault}>Make default</Button> : null}
      </div>
    </div>
  );
}

/** "New guardrail": the presets the server offers, or a blank policy. */
export function PresetDialog({ open, onOpenChange, meta, metaError, onRetry }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  meta: GuardrailMeta | null;
  metaError: string | null;
  onRetry: () => void;
}) {
  const navigate = useNavigate();
  const start = (preset?: string) => {
    onOpenChange(false);
    void navigate({ to: "/admin/organization/guardrails/$policyId", params: { policyId: "new" }, search: preset ? { preset } : {} });
  };
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>New guardrail</DialogTitle>
          <DialogDescription>Presets are starting points; every rule can be edited before you save. Nothing applies to traffic until the policy is the default or set on a key.</DialogDescription>
        </DialogHeader>
        {metaError ? <ErrorBanner message={`Could not load presets: ${metaError}`} onRetry={onRetry} /> : null}
        <div className="grid gap-2 sm:grid-cols-2">
          <button type="button" onClick={() => start()} className="cursor-pointer rounded-lg border border-dashed border-border p-3 text-left transition-colors hover:bg-accent/50">
            <span className="block text-sm font-semibold">Blank</span>
            <span className="mt-1 block text-xs text-muted-foreground">No rules. Add the ones you need.</span>
          </button>
          {(meta?.presets ?? []).map((p) => (
            <button key={p.key} type="button" onClick={() => start(p.key)} className="cursor-pointer rounded-lg border border-border p-3 text-left transition-colors hover:bg-accent/50">
              <span className="block text-sm font-semibold">{p.name}</span>
              <span className="mt-1 block text-xs text-muted-foreground">{p.description}</span>
              <span className="mt-2 flex flex-wrap gap-1">
                {p.policy.rules.filter((r) => r.enabled).slice(0, 4).map((r) => (
                  <span key={r.id} className={cn("rounded-full border px-1.5 py-px text-[10px]", ACTION_CLASS[r.action])}>{r.type} · {r.action}</span>
                ))}
              </span>
            </button>
          ))}
        </div>
        {!meta && !metaError ? <p role="status" className="text-xs text-muted-foreground">Loading presets…</p> : null}
      </DialogContent>
    </Dialog>
  );
}
