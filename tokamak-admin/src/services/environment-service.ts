import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

export type EnvironmentRow = {
  name: string;
  sensitive: boolean;
  state: string;
  source: string;
  value?: string;
  comparison?: string;
  fingerprints?: string[];
  requirements?: { key: string; equals: string }[];
  item?: string;
};

export type EnvironmentReport = {
  service: string;
  environment: string;
  profile: string;
  image_version: string;
  pod: string;
  started_at: string;
  catalog_version: string;
  digest: string;
  rows: EnvironmentRow[];
};

export type ObservedReport = {
  report: EnvironmentReport;
  observed_at: string;
  stale: boolean;
};

export type EnvironmentView = {
  reports: ObservedReport[];
  checks: { name: string; status: string }[];
  coverage: string;
};

export const environmentService = {
  list: (signal?: AbortSignal): Promise<EnvironmentView> =>
    fetchJsonWithAuth<EnvironmentView>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config/environment`,
      { signal },
    ),
};
