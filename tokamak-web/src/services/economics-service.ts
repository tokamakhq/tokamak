import { fetchJsonWithAuth, fetchWithAuth } from "@/lib/api-client";
import type { Experiment, WorkloadComparison } from "@tokamak/analytics";
declare const TOKAMAK_API_BASE_URL: string;
export interface GitHubMapping {
  installation_id: number;
  organization_id: number;
  reporter_ns: string;
  required_checks: string[];
}
export interface GitHubEvidence {
  installation_id: number;
  repository: string;
  pr_number: number;
  state: string;
  head_sha: string;
  ci_green: boolean;
  refreshed_at: string | null;
}
const base = `${TOKAMAK_API_BASE_URL}v1/`;
export interface RunReport {
  schema_version: string;
  run: {
    id: string;
    organization_id: number;
    workload: string;
    acceptance: string;
    state: string;
  };
  executions: number;
  tokens: number;
  costs_by_basis: Record<string, string>;
  supplier_estimate_usd: string;
  priced_executions: number;
  outcome_status: string | null;
  provider_children: {
    execution_id: string;
    child_seq: number;
    provider: string;
    model: string;
    evidence_kind: string;
    outcome: string;
    billable: boolean;
    rated_actual: string | null;
  }[];
  children_truncated: boolean;
}
export const economicsService = {
  run: (id: string) =>
    fetchJsonWithAuth<RunReport>(
      `${base}workload-runs/${encodeURIComponent(id)}`,
    ),

  declareExperiment: (
    data: Pick<
      Experiment,
      "external_id" | "baseline" | "candidate" | "basis" | "slo_ms"
    >,
  ) =>
    fetchJsonWithAuth<Experiment>(`${base}workload-experiments`, {
      method: "POST",
      body: JSON.stringify(data),
    }),
  compare: (id: string) =>
    fetchJsonWithAuth<WorkloadComparison>(
      `${base}workload-experiments/${encodeURIComponent(id)}`,
    ),
  promote: (id: string) =>
    fetchJsonWithAuth<WorkloadComparison>(
      `${base}workload-experiments/${encodeURIComponent(id)}/promote`,
      { method: "POST" },
    ),

  mappings: () =>
    fetchJsonWithAuth<{
      organization_id: number;
      configured: boolean;
      data: GitHubMapping[];
    }>(`${base}integrations/github`),
  evidence: () =>
    fetchJsonWithAuth<{ organization_id: number; data: GitHubEvidence[] }>(
      `${base}integrations/github/evidence`,
    ),
  map: async (mapping: Omit<GitHubMapping, "organization_id">) => {
    const response = await fetchWithAuth(`${base}integrations/github`, {
      method: "POST",
      body: JSON.stringify(mapping),
    });
    if (!response.ok)
      throw new Error(
        "Could not approve the installation. Check its operator approval and reporter settings.",
      );
  },
};
