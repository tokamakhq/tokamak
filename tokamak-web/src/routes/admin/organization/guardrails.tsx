import { createFileRoute, useNavigate } from "@tanstack/react-router";

import { GuardrailsPage } from "@/components/guardrails/guardrails-page";
import { GUARDRAIL_TABS, type GuardrailTab } from "@/components/guardrails/guardrail-model";

// Organization settings → Guardrails: the organization's content policies,
// their matches, the sandbox, per-key policies and settings (org.admin, behind
// the platform-switched `guardrails` feature). A sibling of
// /admin/organization/settings, joined to it by the settings tabs. The section
// rides `?tab=` and the sandbox's policy `?policy=`, so each is a link.
interface GuardrailsSearch {
  tab?: GuardrailTab;
  policy?: string;
}

function validateSearch(search: Record<string, unknown>): GuardrailsSearch {
  const out: GuardrailsSearch = {};
  if (GUARDRAIL_TABS.includes(search.tab as GuardrailTab)) out.tab = search.tab as GuardrailTab;
  if (typeof search.policy === "string" && /^[\w-]{1,64}$/.test(search.policy)) out.policy = search.policy;
  return out;
}

function GuardrailsRoute() {
  const { tab, policy } = Route.useSearch();
  const navigate = useNavigate();
  return (
    <GuardrailsPage
      tab={tab ?? "policies"}
      policy={policy}
      onTab={(next, nextPolicy) =>
        void navigate({
          to: "/admin/organization/guardrails",
          search: { ...(next === "policies" ? {} : { tab: next }), ...(nextPolicy ? { policy: nextPolicy } : {}) },
          replace: !nextPolicy,
        })
      }
    />
  );
}

export const Route = createFileRoute("/admin/organization/guardrails")({
  validateSearch,
  component: GuardrailsRoute,
});
