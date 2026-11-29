import { KeyRound } from "lucide-react";
import { PageHeader } from "@tokamak/ui";
import { EmptyState } from "@tokamak/analytics";

/** The organization has not switched BYOK on (the feature flag, or a 403 byok_disabled). */
export function ByokDisabled() {
  return (
    <div className="min-w-0 space-y-6" data-testid="byok-disabled">
      <PageHeader as="h1" title="Providers" description="Route requests through your own provider accounts. Your contract, your rate limits, your invoice." />
      <EmptyState
        icon={<KeyRound className="size-4" aria-hidden />}
        title="BYOK is not enabled for this organization — ask Tokamak support"
        description="Bring your own key lets an organization route requests through its own Anthropic or OpenAI account. Tokamak support can switch it on."
      />
    </div>
  );
}
