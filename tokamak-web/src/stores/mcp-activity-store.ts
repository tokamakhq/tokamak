import { create } from "zustand";
import { mcpActivityService, type McpActivityFilter, type McpActivityPage, type McpActivityScope } from "@/services/mcp-activity-service";

interface Selection { userId: string; organizationId: number; scope: McpActivityScope }
interface State {
  selection: Selection | null; filter: McpActivityFilter; page: McpActivityPage | null;
  loading: boolean; error: string | null; updatedAt: number | null;
  load: (selection: Selection, filter: McpActivityFilter) => Promise<void>;
  reset: () => void;
}
const empty = { selection: null, filter: { hours: 24 as const, outcome: "" as const }, page: null, loading: false, error: null, updatedAt: null };
export function sameActivitySelection(a: Selection | null, b: Selection): boolean {
  return a?.userId === b.userId && a.organizationId === b.organizationId && a.scope === b.scope;
}

export const useMcpActivityStore = create<State>((set, get) => {
  let generation = 0;
  return {
    ...empty,
    async load(selection, filter) {
      const current = ++generation;
      const previous = get();
      const same = sameActivitySelection(previous.selection, selection) && JSON.stringify(previous.filter) === JSON.stringify(filter);
      set({ selection, filter, loading: true, error: null, ...(same ? {} : { page: null, updatedAt: null }) });
      try {
        const page = await mcpActivityService.read(selection.organizationId, selection.scope, filter);
        if (current === generation) set({ page, loading: false, updatedAt: Date.now() });
      } catch (error) {
        if (current === generation) set({ loading: false, error: error instanceof Error ? error.message : "Could not load MCP activity." });
      }
    },
    reset() { generation++; set(empty); },
  };
});
