import { ApiError, fetchWithAuth } from "@/lib/api-client";
import { apiUrl } from "@/lib/api-origin";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

export interface GenerationEvidence {
  id: string;
  client_request_id?: string;
  billing_status: string;
  resolution?: string;
  admission_kind?: string;
  billing_mode?: string;
  attempt_state?: string;
  total_cost?: string;
  rated_cost?: string;
  authorized_amount?: string;
  currency?: string;
  pricing_version?: string;
  settlement_policy_version?: string;
  model?: string;
  upstream_model?: string;
  provider_name?: string;
  serving_provider?: string;
  provider_request_id?: string;
  created_at?: string;
  provider_first_contact_at?: string;
  settled_at?: string;
}

/** Preserve numeric JSON lexemes, including exact generation money, as strings.
 * Validate the original JSON first; quoted strings (including escaped quotes)
 * are consumed whole, so numbers inside names/IDs cannot be rewritten.
 */
export function parseEvidenceJson(text: string): unknown {
  JSON.parse(text);
  return JSON.parse(
    text.replace(
      /"(?:\\.|[^"\\])*"|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g,
      (token) => (token.startsWith('"') ? token : `"${token}"`),
    ),
  );
}

function record(value: unknown): GenerationEvidence {
  if (
    !value ||
    typeof value !== "object" ||
    !("id" in value) ||
    typeof value.id !== "string" ||
    !("billing_status" in value) ||
    typeof value.billing_status !== "string"
  )
    throw new Error("Generation evidence is unavailable: unexpected response.");
  const source = value as Record<string, unknown>;
  // Copy only scalar fields used by this view. No raw request/response content.
  const result: GenerationEvidence = {
    id: value.id,
    billing_status: value.billing_status,
  };
  const fields = [
    "client_request_id",
    "resolution",
    "admission_kind",
    "billing_mode",
    "attempt_state",
    "total_cost",
    "rated_cost",
    "authorized_amount",
    "currency",
    "pricing_version",
    "settlement_policy_version",
    "model",
    "upstream_model",
    "provider_name",
    "serving_provider",
    "provider_request_id",
    "created_at",
    "provider_first_contact_at",
    "settled_at",
  ] as const;
  for (const field of fields)
    if (typeof source[field] === "string") result[field] = source[field];
  return result;
}

export function generationEvidenceService(identity: {
  userId: string;
  organizationId: number;
}) {
  function assertCurrent() {
    const org = useOrganizationStore.getState();
    if (
      org.isSwitching ||
      org.activeOrganizationId !== identity.organizationId ||
      useAuth.getState().user?.id !== identity.userId
    )
      throw new Error(
        "Organization or account changed. Reopen this investigation.",
      );
  }
  async function get(
    path: string,
    signal?: AbortSignal,
  ): Promise<Record<string, unknown>> {
    assertCurrent();
    const response = await fetchWithAuth(apiUrl(path), { signal });
    assertCurrent();
    // The gateway asserts the acting organization. Another tab/device can
    // change server-side context without updating this tab's local store.
    const assertedOrg = response.headers.get("X-Tokamak-Organization-Id");
    if (assertedOrg !== String(identity.organizationId))
      throw new Error(
        "Cannot verify this evidence belongs to the current organization. Reload and try again.",
      );
    if (!response.ok)
      throw new ApiError(
        response.status,
        response.status === 404
          ? "Generation not found in this organization, or its evidence is no longer available."
          : "Could not load generation evidence. Try again.",
      );
    const parsed = parseEvidenceJson(await response.text());
    assertCurrent();
    if (!parsed || typeof parsed !== "object")
      throw new Error("Unexpected generation response.");
    return parsed as Record<string, unknown>;
  }
  return {
    async byExecution(id: string, signal?: AbortSignal) {
      if (
        !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(
          id,
        )
      )
        throw new Error("Enter a canonical execution ID (UUID).");
      const response = await get(
        `v1/generation?${new URLSearchParams({ id })}`,
        signal,
      );
      const evidence = record(response.data);
      if (evidence.id.toLowerCase() !== id.toLowerCase())
        throw new Error(
          "Generation response did not match the requested execution.",
        );
      return evidence;
    },
    async byCorrelation(id: string, signal?: AbortSignal) {
      if (!id.trim()) throw new Error("Enter a client request ID.");
      const response = await get(
        `v1/generations?${new URLSearchParams({ client_request_id: id.trim(), limit: "50" })}`,
        signal,
      );
      if (
        !Array.isArray(response.data) ||
        typeof response.has_more !== "boolean"
      )
        throw new Error("Unexpected correlation response.");
      const data = response.data.map(record);
      if (data.some((row) => row.client_request_id !== id.trim()))
        throw new Error("Correlation response did not match the request.");
      return { data, hasMore: response.has_more };
    },
  };
}
