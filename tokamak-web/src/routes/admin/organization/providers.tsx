import { createFileRoute, useNavigate } from "@tanstack/react-router";

import { ProvidersPage } from "@/components/providers/providers-page";
import { PROVIDERS_TABS, type ProvidersTab } from "@/components/providers/byok-model";

// Providers — the organization's own provider keys (bring your own key), a
// destination of the rail's Organization group when the `byok` feature is on.
// Every member may open it: without org.providers.manage it is the read-only
// list of models the organization's keys serve. The tab rides the URL so a
// section is a link (/admin/organization/providers?tab=prices).
function ProvidersRoute() {
  const { tab } = Route.useSearch();
  const navigate = useNavigate();
  return (
    <ProvidersPage
      tab={tab ?? "keys"}
      onTab={(next) => void navigate({ to: "/admin/organization/providers", search: next === "keys" ? {} : { tab: next }, replace: true })}
    />
  );
}

export const Route = createFileRoute("/admin/organization/providers")({
  validateSearch: (search: Record<string, unknown>): { tab?: ProvidersTab } =>
    PROVIDERS_TABS.includes(search.tab as ProvidersTab) ? { tab: search.tab as ProvidersTab } : {},
  component: ProvidersRoute,
});
