import { fetchJsonWithAuth } from "@/lib/api-client";
import { notifyAdminWriteOccurred } from "@/stores/admin-store";

// Audio — the typed surface over the speech and Realtime settings at
// /v1/admin/audio-settings, gated by admin.settings.manage.
//
// The thirteen settings are also rows in Platform settings; this endpoint
// edits them as one form and validates a save whole, so a refused field never
// leaves it half-applied. Storage is shared with the generic path (same
// override rows, audit records and hot-reload publish), and every setting is
// hot: core reads it per request.

declare const TOKAMAK_API_BASE_URL: string;

const BASE = `${TOKAMAK_API_BASE_URL}v1/admin/audio-settings`;

export interface AudioSettings {
  speech_enabled: boolean;
  speech_model: string;
  speech_fallback_model: string;
  speech_voice: string;
  speech_format: string;
  speech_retries: number;
  speech_max_input_chars: number;
  realtime_enabled: boolean;
  realtime_transcription_model: string;
  realtime_max_session_seconds: number;
  realtime_idle_timeout_seconds: number;
  realtime_output_cap: number;
  realtime_max_sessions_per_org: number;
}

export type AudioField = keyof AudioSettings;

export interface AudioSettingsResponse {
  settings: AudioSettings;
  /** What "Restore defaults" returns each field to: the deployment value. */
  defaults: AudioSettings;
  sources: Record<AudioField, "admin" | "env" | string>;
  bounds: Partial<Record<AudioField, { min: number; max: number }>>;
  options: { voices: string[]; formats: string[] };
  hot: boolean;
}

export const audioSettingsService = {
  get: (): Promise<AudioSettingsResponse> => fetchJsonWithAuth<AudioSettingsResponse>(BASE),

  /** Stores the given fields as admin overrides; the others are untouched.
   * An optional model sent empty drops its override. */
  update: async (changes: Partial<AudioSettings>): Promise<AudioSettingsResponse> => {
    const result = await fetchJsonWithAuth<AudioSettingsResponse>(BASE, {
      method: "PUT",
      body: JSON.stringify(changes),
    });
    notifyAdminWriteOccurred();
    return result;
  },

  /** Drops every audio override, restoring the deployment values. */
  reset: async (): Promise<AudioSettingsResponse> => {
    const result = await fetchJsonWithAuth<AudioSettingsResponse>(`${BASE}/override`, {
      method: "DELETE",
    });
    notifyAdminWriteOccurred();
    return result;
  },
};
