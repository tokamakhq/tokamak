import { useState } from "react";
import { History, RotateCcw } from "lucide-react";
import {
  Badge,
  Button,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, formatRelative } from "@tokamak/analytics";

import { errorMessage } from "@/components/capture/capture-access";
import { useLoaded } from "@/components/people/people-data";
import { guardrailService, type GuardrailPolicy } from "@/services/guardrail-service";
import { useGuardrailStore } from "@/stores/guardrail-store";
import { RuleChipList } from "./guardrail-ui";

// A policy's saved versions, newest first, with Revert: reverting saves the
// chosen version's rules as a new version (history is never rewritten).

export function PolicyHistorySheet({ open, onOpenChange, orgId, policy, onReverted }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  orgId: number;
  policy: GuardrailPolicy;
  onReverted: (policy: GuardrailPolicy) => void;
}) {
  const history = useLoaded(() => guardrailService.history(policy.id), [orgId, policy.id, policy.version], open);
  const revertPolicy = useGuardrailStore((s) => s.revertPolicy);
  const [busy, setBusy] = useState<number | null>(null);
  const versions = [...(history.data ?? [])].sort((a, b) => b.version - a.version);

  const revert = async (version: number) => {
    setBusy(version);
    try {
      const p = await revertPolicy(orgId, policy.id, version);
      toast.success(`Restored v${version} as v${p.version}`);
      onReverted(p);
      onOpenChange(false);
    } catch (err) {
      toast.error(errorMessage(err, "The version could not be restored."));
    } finally {
      setBusy(null);
    }
  };

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent className="w-full overflow-y-auto sm:max-w-lg">
        <SheetHeader>
          <SheetTitle className="flex items-center gap-2"><History className="size-4" aria-hidden /> History · <span className="font-mono">{policy.name}</span></SheetTitle>
          <SheetDescription>Every saved version. Restoring one saves it again as the newest version.</SheetDescription>
        </SheetHeader>
        <div className="space-y-3 px-4 pb-6">
          {history.error ? <ErrorBanner message={`Could not load the history: ${history.error}`} onRetry={history.reload} /> : null}
          {history.loading && !history.data ? <p role="status" className="text-sm text-muted-foreground">Loading versions…</p> : null}
          {versions.map((v) => {
            const current = v.version === policy.version;
            return (
              <div key={v.version} className="space-y-2 rounded-lg border border-border p-3">
                <div className="flex items-start justify-between gap-3">
                  <div className="min-w-0">
                    <p className="flex flex-wrap items-center gap-1.5 text-sm font-medium">
                      <Badge variant="outline" className="text-[11px] tabular-nums">v{v.version}</Badge>
                      <span className="truncate font-mono">{v.name}</span>
                      {current ? <Badge variant="outline" className="border-primary/30 bg-primary/10 text-[11px] text-primary">Current</Badge> : null}
                      {!v.enabled ? <Badge variant="outline" className="bg-muted text-[11px] text-muted-foreground">Disabled</Badge> : null}
                    </p>
                    <p className="mt-1 text-xs text-muted-foreground" title={v.changed_at}>
                      {v.changed_by || "Someone"} · {formatRelative(v.changed_at)} · {v.rules.length} {v.rules.length === 1 ? "rule" : "rules"}
                    </p>
                    {v.change_note ? <p className="mt-1 text-xs">“{v.change_note}”</p> : null}
                  </div>
                  {!current ? (
                    <Button size="xs" variant="outline" disabled={busy !== null} onClick={() => void revert(v.version)}>
                      <RotateCcw aria-hidden /> {busy === v.version ? "Restoring…" : "Restore"}
                    </Button>
                  ) : null}
                </div>
                <RuleChipList rules={v.rules} max={8} />
              </div>
            );
          })}
          {history.data && versions.length === 0 ? <p className="text-sm text-muted-foreground">No saved versions yet.</p> : null}
        </div>
      </SheetContent>
    </Sheet>
  );
}
