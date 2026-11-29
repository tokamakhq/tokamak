import { create } from "zustand";
import { mcpService, type McpOrganizationSettings } from "@/services/mcp-service";
import { sameMcpSelection } from "@/stores/mcp-store";

interface State {
  selection: { userId: string; organizationId: number } | null;
  settings: McpOrganizationSettings | null;
  loading: boolean;
  saving: boolean;
  error: string | null;
  load: (userId: string, organizationId: number) => Promise<void>;
  save: (userId: string, organizationId: number, enabled: boolean) => Promise<void>;
  saveIdentityDomains: (userId: string, organizationId: number, domains: string[]) => Promise<boolean>;
  saveLegacyEmailActor: (userId: string, organizationId: number, on: boolean) => Promise<void>;
  reset: () => void;
}

const empty = { selection: null, settings: null, loading: false, saving: false, error: null };

export const useMcpOrganizationStore = create<State>((set, get) => {
  let generation = 0;
  return {
    ...empty,
    async load(userId, organizationId) {
      const current = ++generation;
      set({ ...empty, selection: { userId, organizationId }, loading: true });
      try {
        const settings = await mcpService.organizationSettings(organizationId);
        if (current === generation) set({ settings, loading: false });
      } catch (error) {
        if (current === generation) set({ loading: false, error: error instanceof Error ? error.message : "Could not load MCP settings." });
      }
    },
    async save(userId, organizationId, enabled) {
      if (!sameMcpSelection(get().selection, userId, organizationId) || !get().settings || get().saving) return;
      const current = generation;
      set({ saving: true, error: null });
      try {
        const settings = await mcpService.setOrganizationSettings(organizationId, enabled);
        if (current === generation) set({ settings, saving: false });
      } catch (error) {
        if (current === generation) set({ saving: false, error: error instanceof Error ? error.message : "Could not save MCP settings." });
      }
    },
    async saveIdentityDomains(userId, organizationId, domains) {
      if (!sameMcpSelection(get().selection, userId, organizationId) || !get().settings || get().saving) return false;
      const current = generation;
      set({ saving: true, error: null });
      try {
        const settings = await mcpService.setIdentityDomains(organizationId, domains);
        if (current === generation) set({ settings, saving: false });
        return current === generation;
      } catch (error) {
        if (current === generation) set({ saving: false, error: error instanceof Error ? error.message : "Could not save identity domains." });
        return false;
      }
    },
    async saveLegacyEmailActor(userId, organizationId, on) {
      if (!sameMcpSelection(get().selection, userId, organizationId) || !get().settings || get().saving) return;
      const current = generation;
      set({ saving: true, error: null });
      try {
        const settings = await mcpService.setLegacyEmailActor(organizationId, on);
        if (current === generation) set({ settings, saving: false });
      } catch (error) {
        if (current === generation) set({ saving: false, error: error instanceof Error ? error.message : "Could not save MCP settings." });
      }
    },
    reset() { generation++; set(empty); },
  };
});
