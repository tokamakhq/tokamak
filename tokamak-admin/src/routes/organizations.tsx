import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { OrganizationAdmin } from "@/components/admin/organization-admin";
import type { OrganizationSheetTab } from "@/components/admin/organization-admin";

// ?org=<id>&tab=<tab> opens that organization's side panel on that tab — the
// BYOK overview links rows here. Anything else is dropped.
interface OrganizationsSearch {
  org?: number;
  tab?: OrganizationSheetTab;
}

const SHEET_TABS: OrganizationSheetTab[] = ["features", "usage", "teams", "claude-pool", "byok", "capture", "guardrails"];

function validateSearch(search: Record<string, unknown>): OrganizationsSearch {
  const out: OrganizationsSearch = {};
  const org = Number(search.org);
  if (Number.isInteger(org) && org > 0) out.org = org;
  if (typeof search.tab === "string" && (SHEET_TABS as string[]).includes(search.tab)) {
    out.tab = search.tab as OrganizationSheetTab;
  }
  return out;
}

function OrganizationsRoute() {
  const { org, tab } = Route.useSearch();
  const navigate = useNavigate({ from: "/organizations" });
  return (
    <OrganizationAdmin
      initialOrgId={org}
      initialTab={tab}
      onSheetClose={() => {
        if (org !== undefined || tab !== undefined) void navigate({ to: "/organizations", search: {}, replace: true });
      }}
    />
  );
}

export const Route = createFileRoute("/organizations")({ validateSearch, component: OrganizationsRoute });
