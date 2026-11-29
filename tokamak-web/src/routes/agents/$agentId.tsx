import { createFileRoute, useParams } from "@tanstack/react-router";
import { AgentDetailPage } from "@/components/agents/agent-detail";
import { ManagedAgentDetailPage } from "@/components/agents/managed-agent-detail";
import { isManagedAgentId } from "@/components/agents/managed-agents-model";
import { validateSearchRecord } from "@/lib/search-record";

// /agents/$agentId — either a managed agent (sa_…, a service account the
// organization owns) or one personal-key agent label (claude_code, codex,
// opencode, custom:<hex>, or "none" for Unassigned) with its linked keys and
// the usage recorded under it.
function AgentRoute() {
  const { agentId } = useParams({ from: "/agents/$agentId" });
  return isManagedAgentId(agentId) ? <ManagedAgentDetailPage /> : <AgentDetailPage />;
}

export const Route = createFileRoute("/agents/$agentId")({
  validateSearch: validateSearchRecord,
  component: AgentRoute,
});
