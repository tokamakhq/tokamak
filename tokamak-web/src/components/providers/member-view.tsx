import { PageHeader } from "@tokamak/ui";
import { EmptyState, ErrorBanner, Panel } from "@tokamak/analytics";

import { byokService, isByokDisabled, type MemberProviderModel, type Precedence } from "@/services/byok-service";
import { errorMessage, useByokLoad } from "./byok-hooks";
import { modelFallsBack, modelTail, type Tone } from "./byok-model";
import { Callout, Cell, DataTable, ModelCell, Pill, Row } from "./byok-ui";
import { ByokDisabled } from "./byok-disabled";

/** Where a member's request for this model is served, given the key's health and the routing choice. */
function servedBy(model: MemberProviderModel, precedence: Precedence): { served: string; status: string; tone: Tone } {
  if (model.status === "active") return { served: model.alias, status: "Healthy", tone: "green" };
  const status = model.status === "invalid" ? "Your key failed" : "Your key disabled";
  if (!modelFallsBack(model, precedence)) return { served: "Unavailable", status, tone: "red" };
  return { served: "Tokamak (fallback)", status, tone: "amber" };
}

/**
 * Providers for a member without org.providers.manage (mock 15): which models
 * the organization's keys serve and their health. No controls, no prices.
 */
export function MemberProvidersView({ orgId, orgName }: { orgId: number; orgName?: string }) {
  const models = useByokLoad(`member-models:${orgId}`, byokService.memberModels);
  if (isByokDisabled(models.error)) return <ByokDisabled />;
  const data = models.data;
  const org = orgName ?? "your organization";
  return (
    <div className="min-w-0 space-y-6" data-testid="byok-member-view">
      <PageHeader as="h1" title="Providers" description="Your organization routes some models through its own provider keys." />
      <Callout tone="info" title={`You can see which models use ${orgName ? `${orgName}'s` : "your organization's"} own keys`}>
        Only owners and admins can add, rotate or remove keys and change internal prices.
      </Callout>
      {models.error ? <ErrorBanner message={errorMessage(models.error, "Could not load the models your organization's keys serve.")} onRetry={models.reload} /> : null}
      <Panel title="Models and where they are served" bodyClassName="p-0">
        {!data ? (
          <p role="status" className="p-4 text-sm text-muted-foreground">{models.error ? "Unavailable." : "Loading…"}</p>
        ) : data.models.length === 0 ? (
          <div className="p-4">
            <EmptyState title="No models use your organization's keys yet" description={`Every request in ${org} is served by Tokamak at list price.`} />
          </div>
        ) : (
          <DataTable data-testid="byok-member-models" head={[{ label: "Model" }, { label: "Served by" }, { label: "Status" }]}>
            {data.models.map((m) => {
              const s = servedBy(m, data.precedence);
              return (
                <Row key={`${m.model_public_id}-${m.alias}`}>
                  <Cell><ModelCell name={modelTail(m.model_public_id)} sub={m.model_public_id} /></Cell>
                  <Cell>{s.served}</Cell>
                  <Cell><Pill tone={s.tone} dot>{s.status}</Pill></Cell>
                </Row>
              );
            })}
          </DataTable>
        )}
      </Panel>
    </div>
  );
}
