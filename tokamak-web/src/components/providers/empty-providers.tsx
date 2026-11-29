import { Lock, Plus } from "lucide-react";
import { Button } from "@tokamak/ui";

import type { ByokSettings, ByokTemplate, ProviderKind } from "@/services/byok-service";
import { kindAllowed, kindMeta } from "./byok-model";
import { Callout, Pill, ProviderLogo } from "./byok-ui";

const STEPS = [
  { title: "Connect your provider key", body: "Paste an Anthropic or OpenAI API key. It is encrypted, write-only and only ever sent to the provider's official endpoint." },
  { title: "Pick models from the template", body: "We map your key onto Tokamak's model ids (anthropic/claude-sonnet-5 …) and test that your key can actually use each one." },
  { title: "Set your internal price", body: "Keep Tokamak's list price or enter your contract rate. It drives analytics, Insights and budgets — Tokamak charges $0 for these requests." },
];

/** Providers before the first key (mock 01): the promise, how it works, and where to start. */
export function EmptyProviders({ settings, templates, onAdd }: { settings?: ByokSettings; templates: ByokTemplate[]; onAdd: (kind: ProviderKind) => void }) {
  const templateCount = (kind: string) => templates.find((t) => t.kind === kind)?.models?.length;
  const cards = [
    { kind: "anthropic", chips: ["Claude Code ready"] },
    { kind: "openai", chips: ["Codex ready"] },
  ];
  return (
    <div className="space-y-6" data-testid="byok-empty">
      <Callout tone="primary" title="Requests served by your key are not charged to your Tokamak credit">
        Tokamak still meters every request at the internal price you set, so Analytics, Insights and budgets keep working. If your key fails, requests fall back to Tokamak at list price unless you choose <b>Your key only</b>.
      </Callout>
      <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
        {STEPS.map((step, i) => (
          <div key={step.title} className="rounded-xl border border-border bg-card p-4">
            <div className="flex items-center gap-2">
              <span className="grid size-[22px] place-items-center rounded-full border border-primary text-[11px] font-semibold text-primary">{i + 1}</span>
              <p className="text-sm font-semibold">{step.title}</p>
            </div>
            <p className="mt-2 text-xs text-muted-foreground">{step.body}</p>
          </div>
        ))}
      </div>
      <div>
        <p className="mb-3 text-sm font-semibold">Add a provider</p>
        <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
          {cards.map(({ kind, chips }) => {
            const meta = kindMeta(kind);
            const allowed = kindAllowed(kind, settings?.allowed_kinds);
            const count = templateCount(kind);
            return (
              <div key={kind} className="flex flex-col gap-3 rounded-xl border border-border bg-card p-4">
                <div className="flex items-center gap-3">
                  <ProviderLogo kind={kind} size={34} />
                  <div>
                    <p className="text-sm font-semibold">{meta.label}</p>
                    <p className="text-xs text-muted-foreground">{meta.api} · {meta.host}</p>
                  </div>
                </div>
                <div className="flex flex-wrap gap-2">
                  {count ? <Pill>{count} models in template</Pill> : null}
                  {chips.map((c) => <Pill key={c}>{c}</Pill>)}
                  {!allowed && <Pill tone="amber">Not allowed for this organization</Pill>}
                </div>
                <div>
                  <Button size="sm" disabled={!allowed} onClick={() => onAdd(kind)} data-testid={`byok-add-${kind}`}>
                    <Plus aria-hidden /> Add {meta.label} key
                  </Button>
                </div>
              </div>
            );
          })}
          <div className="flex flex-col gap-3 rounded-xl border border-border bg-card p-4 opacity-80">
            <div className="flex items-center gap-3">
              <ProviderLogo kind="google" size={34} />
              <div>
                <p className="text-sm font-semibold">Google AI Studio</p>
                <p className="text-xs text-muted-foreground">OpenAI-compatible · generativelanguage.googleapis.com</p>
              </div>
            </div>
            <div className="flex flex-wrap gap-2">
              <Pill>Chat only</Pill>
              <Pill>Coming soon</Pill>
            </div>
            <div>
              <Button size="sm" variant="outline" disabled>Coming soon</Button>
            </div>
          </div>
        </div>
      </div>
      <p className="text-[11px] text-muted-foreground">
        <Lock className="mr-1 inline size-3 align-[-2px]" aria-hidden />
        Keys are managed by owners and admins (org.providers.manage). API keys (sk_live_…) can never read or change provider keys.
      </p>
    </div>
  );
}
