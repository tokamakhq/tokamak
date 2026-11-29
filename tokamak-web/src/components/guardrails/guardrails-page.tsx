import { useState } from "react";
import { FlaskConical, KeyRound, ListFilter, Plus, Settings2, ShieldCheck } from "lucide-react";
import { Button, PageHeader, Tabs, TabsContent, TabsList, TabsTrigger } from "@tokamak/ui";
import { EmptyState, ErrorBanner } from "@tokamak/analytics";

import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";
import { useGuardrailMeta, useGuardrailOverview } from "./guardrail-data";
import { GuardrailGate, type GuardrailAccess } from "./guardrail-gate";
import { GUARDRAIL_TAB_LABEL, type GuardrailTab } from "./guardrail-model";
import { EnforcementBanner } from "./guardrail-ui";
import { KeysTab } from "./keys-tab";
import { MatchesTab } from "./matches-tab";
import { PoliciesTab, PresetDialog } from "./policies-tab";
import { SettingsTab } from "./settings-tab";
import { TestTab } from "./test-tab";

// Organization settings → Guardrails (/admin/organization/guardrails), for the
// organization's owners and administrators (org.admin) once the platform
// operator switched the `guardrails` feature on. Named policies screen what
// members and keys send to models: one is the default for every key, and a key
// may carry its own. The section rides `?tab=` so each is a link; the sandbox
// takes `?policy=` to preselect a policy. Contract: /v1/admin/active-org/
// guardrails* and …/guardrail-settings* (tokamak-services core).

const TAB_ICON: Record<GuardrailTab, typeof ShieldCheck> = {
  policies: ShieldCheck,
  matches: ListFilter,
  test: FlaskConical,
  keys: KeyRound,
  settings: Settings2,
};

export interface GuardrailsPageProps {
  tab: GuardrailTab;
  /** The policy the sandbox opens with. */
  policy?: string;
  onTab: (tab: GuardrailTab, policy?: string) => void;
}

export function GuardrailsPage(props: GuardrailsPageProps) {
  return (
    <div className="min-w-0 space-y-6" data-testid="guardrails-page">
      <PageHeader
        as="h1"
        title="Guardrails"
        description="Screen what your members and keys send to models. Changes apply within 30 seconds, with no client changes."
      />
      <OrganizationSettingsTabs active="guardrails" />
      <GuardrailGate>{(access) => <Body access={access} {...props} />}</GuardrailGate>
    </div>
  );
}

function Body({ access, tab, policy, onTab }: GuardrailsPageProps & { access: GuardrailAccess }) {
  const orgId = access.orgId;
  const overview = useGuardrailOverview(orgId);
  const meta = useGuardrailMeta(orgId);
  const [presetOpen, setPresetOpen] = useState(false);
  const ov = overview.data;

  if (overview.error && !ov) return <ErrorBanner message={`Could not load guardrails: ${overview.error}`} onRetry={overview.reload} />;
  if (!ov) return <p role="status" className="text-sm text-muted-foreground">Loading guardrails…</p>;
  if (!ov.feature_enabled) {
    return <EmptyState title="Your platform operator turns guardrails on" description="Guardrails are off for this organization; requests are forwarded unchanged until a platform administrator switches them on." />;
  }

  return (
    <>
      <EnforcementBanner enforcement={ov.enforcement} />
      <Tabs value={tab} onValueChange={(v) => onTab(v as GuardrailTab)} className="gap-6 [&>[data-slot=tabs-content]]:mt-0">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <TabsList aria-label="Guardrails sections" className="h-auto w-fit max-w-full flex-wrap justify-start gap-1 p-1 [&_[data-slot=tabs-trigger]]:gap-1.5">
            {(Object.keys(GUARDRAIL_TAB_LABEL) as GuardrailTab[]).map((t) => {
              const Icon = TAB_ICON[t];
              return (
                <TabsTrigger key={t} value={t}>
                  <Icon className="size-3.5" aria-hidden /> {GUARDRAIL_TAB_LABEL[t]}
                </TabsTrigger>
              );
            })}
          </TabsList>
          {tab === "policies" ? (
            <Button size="sm" onClick={() => setPresetOpen(true)} data-testid="guardrail-new">
              <Plus aria-hidden /> New guardrail
            </Button>
          ) : null}
        </div>
        {overview.error ? <ErrorBanner message={`Could not refresh guardrails: ${overview.error}`} onRetry={overview.reload} /> : null}
        <TabsContent value="policies" className="space-y-6">
          <PoliciesTab orgId={orgId} overview={ov} meta={meta.data} onTest={(id) => onTab("test", id)} onNew={() => setPresetOpen(true)} />
        </TabsContent>
        <TabsContent value="matches" className="space-y-6">
          {tab === "matches" ? <MatchesTab orgId={orgId} policies={ov.policies} /> : null}
        </TabsContent>
        <TabsContent value="test" className="space-y-6">
          {tab === "test" ? <TestTab key={policy ?? ""} orgId={orgId} policies={ov.policies} initialPolicy={policy} /> : null}
        </TabsContent>
        <TabsContent value="keys" className="space-y-6">
          {tab === "keys" ? <KeysTab orgId={orgId} policies={ov.policies} /> : null}
        </TabsContent>
        <TabsContent value="settings" className="space-y-6">
          {tab === "settings" ? <SettingsTab orgId={orgId} /> : null}
        </TabsContent>
      </Tabs>
      <PresetDialog open={presetOpen} onOpenChange={setPresetOpen} meta={meta.data} metaError={meta.error} onRetry={meta.reload} />
    </>
  );
}
