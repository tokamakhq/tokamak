import { create } from "zustand";
import { mcpService, type McpConfiguration, type McpConnection } from "@/services/mcp-service";

interface McpSelection { userId: string; organizationId: number }

interface McpState {
  selection: McpSelection | null;
  configuration: McpConfiguration | null;
  connections: McpConnection[];
  loading: boolean;
  revoking: string[];
  error: string | null;
  load: (userId: string, organizationId: number) => Promise<void>;
  revoke: (userId: string, organizationId: number, grantId: string) => Promise<void>;
  reset: () => void;
}

export function sameMcpSelection(selection: McpSelection | null, userId: string, organizationId: number): boolean {
  return selection?.userId === userId && selection.organizationId === organizationId;
}

export const useMcpStore = create<McpState>((set, get) => {
  let generation = 0;
  return {
    selection: null, configuration: null, connections: [], loading: false, revoking: [], error: null,
    async load(userId, organizationId) {
      const current = ++generation;
      set({ selection: { userId, organizationId }, configuration: null, connections: [], loading: true, revoking: [], error: null });
      try {
        const [configuration, connections] = await Promise.all([mcpService.configuration(organizationId), mcpService.connections(organizationId)]);
        if (current !== generation) return;
        set({ configuration, connections, loading: false });
      } catch (error) {
        if (current !== generation) return;
        set({ loading: false, error: error instanceof Error ? error.message : "Could not load MCP connections." });
      }
    },
    async revoke(userId, organizationId, grantId) {
      if (!sameMcpSelection(get().selection, userId, organizationId) || !get().connections.some((connection) => connection.id === grantId)) throw new Error("The selected account changed. Reload before revoking.");
      if (get().revoking.includes(grantId)) return;
      const current = generation;
      set((state) => ({ revoking: [...state.revoking, grantId], error: null }));
      try {
        await mcpService.revoke(grantId);
        if (current !== generation) return;
        set((state) => ({ connections: state.connections.map((connection) => connection.id === grantId ? { ...connection, revoked_at: new Date().toISOString() } : connection), revoking: state.revoking.filter((id) => id !== grantId) }));
      } catch (error) {
        if (current !== generation) return;
        set((state) => ({ revoking: state.revoking.filter((id) => id !== grantId), error: error instanceof Error ? error.message : "Could not revoke the connection." }));
      }
    },
    reset() {
      generation++;
      set({ selection: null, configuration: null, connections: [], loading: false, revoking: [], error: null });
    },
  };
});
