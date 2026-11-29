import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// Mirrors core's domain/platformstatus JSON.

export type FeatureStatus =
  | "operational"
  | "degraded"
  | "unknown"
  | "misconfigured"
  | "failing"
  | "disabled";

export type Tri = "yes" | "no" | "unknown";

export type StatusCheck = {
  name: string;
  kind: "config" | "live";
  level: "ok" | "info" | "warn" | "unknown" | "fail";
  detail?: string;
};

export type StatusFeature = {
  id: string;
  name: string;
  group: string;
  description: string;
  services: string[];
  enabled: Tri;
  configured: Tri;
  correct: Tri;
  status: FeatureStatus;
  summary: string;
  checks: StatusCheck[];
  settings: string[];
};

export type StatusProbe = {
  skipped: boolean;
  ok: boolean;
  detail?: string;
  latency_ms: number;
};

export type StatusService = {
  service: string;
  status: FeatureStatus;
  pods: number;
  stale_pods: number;
  image_versions: string[];
  profile: string;
  last_report_at?: string;
  probe?: StatusProbe;
  detail: string;
};

export type StatusSnapshot = {
  environment: string;
  generated_at: string;
  status: FeatureStatus;
  counts: Partial<Record<FeatureStatus, number>>;
  services: StatusService[];
  features: StatusFeature[];
  coverage: string;
  // Collection problems that weaken the whole snapshot (e.g. reports unreadable).
  notices?: string[];
};

export const platformStatusService = {
  get: (refresh: boolean, signal?: AbortSignal): Promise<StatusSnapshot> =>
    fetchJsonWithAuth<StatusSnapshot>(
      `${TOKAMAK_API_BASE_URL}v1/admin/status${refresh ? "?refresh=true" : ""}`,
      { signal },
    ),
  // The public, unauthenticated summary a status site polls.
  publicUrl: (): string => new URL(`${TOKAMAK_API_BASE_URL}v1/status`, window.location.href).toString(),
};
