import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// Platform settings — the typed env-settings surface at /v1/admin/config.
// Requires the platform permission admin.settings.manage (enforced by the
// gateway route row and core's route middleware).
//
// Writes are classed by the backend: reload_class "hot" applies online
// through the running core's configuration snapshot; "restart" is stored and
// applied at the next core boot (pending_restart marks the gap).

export const platformSettingsService = {
  list: async (): Promise<{ data: AdminConfigEntry[] }> => {
    return fetchJsonWithAuth<{ data: AdminConfigEntry[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config`,
    );
  },

  update: async (key: string, value: string): Promise<AdminConfigEntry> => {
    return fetchJsonWithAuth<AdminConfigEntry>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config/${encodeURIComponent(key)}`,
      {
        method: "PATCH",
        body: JSON.stringify({ value }),
      },
    );
  },

  resetKey: async (key: string): Promise<AdminConfigEntry> => {
    return fetchJsonWithAuth<AdminConfigEntry>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config/${encodeURIComponent(key)}/override`,
      { method: "DELETE" },
    );
  },

  reloadFromEnv: async (): Promise<{ message: string }> => {
    return fetchJsonWithAuth<{ message: string }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config/reload-env`,
      { method: "POST" },
    );
  },
};
