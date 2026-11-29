import { fetchJsonWithAuth } from "@/lib/api-client";

// Data capture, platform side (tokamak-services/docs/reference/data-capture.md):
// an organization's capture settings, where its records go and the counters.
// Never a record body — member grain is the organization's own admins'.
//
// Mirrors GET /v1/admin/organizations/:id/capture and
// PUT /v1/admin/organizations/:id/capture-settings.

declare const TOKAMAK_API_BASE_URL: string;

const ADMIN = `${TOKAMAK_API_BASE_URL}v1/admin`;

export type CaptureMode = "off" | "metadata_only" | "full";
export type CaptureImages = "sidecar" | "inline" | "drop";

export interface CaptureSettings {
  organization_id: number;
  mode: CaptureMode;
  images: CaptureImages;
  raw_sse: boolean;
  retention_days: number;
  member_opt_out_allowed: boolean;
  require_tag: boolean;
  redact: boolean;
  default_tags: string[];
  dropped_count: number;
  updated_at: string;
}

export interface CaptureDestination {
  bucket: string;
  region: string;
  endpoint: string;
  prefix: string;
  path_style: boolean;
  access_key_id: string;
  secret_set: boolean;
  verified_at?: string;
  last_error?: string;
  updated_at: string;
}

export interface CaptureStats {
  records_24h: number;
  records_7d: number;
  stored_bytes_7d: number;
  staged: number;
  oldest_staged_seconds: number;
  dead_letters: number;
  last_dead_letter_error?: string;
  dropped: number;
  last_upload_at?: string;
  total_records: number;
}

export interface CaptureOverview {
  available: boolean;
  feature_enabled: boolean;
  settings: CaptureSettings;
  destination: CaptureDestination | null;
  destination_kind: "platform" | "org";
  platform_bucket: { bucket: string; prefix: string; quota_bytes: number } | null;
  stats: CaptureStats;
  cipher_available: boolean;
}

export type CaptureSettingsPatch = Partial<
  Pick<CaptureSettings, "mode" | "images" | "raw_sse" | "retention_days" | "member_opt_out_allowed" | "require_tag" | "redact" | "default_tags">
>;

export const CAPTURE_MODE_LABEL: Record<CaptureMode, string> = {
  off: "Off",
  metadata_only: "Metadata only",
  full: "Full",
};

export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  const i = Math.min(units.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return `${(n / 1024 ** i).toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

export const captureAdminService = {
  get: async (orgId: number): Promise<CaptureOverview> =>
    (await fetchJsonWithAuth<{ data: CaptureOverview }>(`${ADMIN}/organizations/${orgId}/capture`)).data,

  updateSettings: async (orgId: number, patch: CaptureSettingsPatch): Promise<CaptureSettings> =>
    (
      await fetchJsonWithAuth<{ data: CaptureSettings }>(`${ADMIN}/organizations/${orgId}/capture-settings`, {
        method: "PUT",
        body: JSON.stringify(patch),
      })
    ).data,
};
