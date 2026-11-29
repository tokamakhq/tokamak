import { createFileRoute } from "@tanstack/react-router";
import { AgentsPage } from "@/components/agents/agents-page";
import { validateSearchRecord } from "@/lib/search-record";

export const Route = createFileRoute("/agents/")({
  validateSearch: validateSearchRecord,
  component: AgentsPage,
});
