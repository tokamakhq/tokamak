import { beforeEach, describe, expect, it, vi } from "vitest";
const state = vi.hoisted(() => ({
  org: 42,
  user: "7",
  switching: false,
  fetch: vi.fn(),
}));
vi.mock("@/stores/organization-store", () => ({
  useOrganizationStore: {
    getState: () => ({
      activeOrganizationId: state.org,
      isSwitching: state.switching,
    }),
  },
}));
vi.mock("@/stores/auth-store", () => ({
  useAuth: { getState: () => ({ user: { id: state.user } }) },
}));
vi.mock("@/lib/api-client", async (original) => ({
  ...(await original<typeof import("@/lib/api-client")>()),
  fetchWithAuth: state.fetch,
}));
import {
  generationEvidenceService,
  parseEvidenceJson,
} from "./generation-evidence-service";
const id = "12345678-1234-4567-8901-123456789012";
const service = () =>
  generationEvidenceService({ userId: "7", organizationId: 42 });
beforeEach(() => {
  state.org = 42;
  state.user = "7";
  state.switching = false;
  state.fetch.mockReset();
});
const response = (data: unknown) =>
  new Response(JSON.stringify(data), {
    headers: { "X-Tokamak-Organization-Id": "42" },
  });

describe("exact generation evidence", () => {
  it("preserves numeric money and large versions without rounding or rewriting strings", () => {
    expect(
      parseEvidenceJson(
        '{"cost":0.12345678901234567890,"version":9007199254740993,"small":1e-20,"name":"model-123 \\"2\\"","ok":true,"absent":null}',
      ),
    ).toMatchObject({
      cost: "0.12345678901234567890",
      version: "9007199254740993",
      small: "1e-20",
      name: 'model-123 "2"',
      ok: true,
      absent: null,
    });
    expect(() => parseEvidenceJson('{"cost":01}')).toThrow();
  });
  it("joins only a matching execution and drops unneeded payload fields", async () => {
    state.fetch.mockResolvedValue(
      response({
        data: {
          id,
          billing_status: "final",
          total_cost: "0.000000000001",
          raw_body: "not displayed",
        },
      }),
    );
    expect(await service().byExecution(id)).toEqual({
      id,
      billing_status: "final",
      total_cost: "0.000000000001",
    });
    expect(state.fetch.mock.calls[0][0]).toContain(`v1/generation?id=${id}`);
    state.fetch.mockResolvedValue(
      response({ data: { id: "different", billing_status: "final" } }),
    );
    await expect(service().byExecution(id)).rejects.toThrow("did not match");
  });
  it("rejects malformed IDs before making a request and treats 404 as unavailable", async () => {
    await expect(service().byExecution("unsafe/id")).rejects.toThrow("UUID");
    expect(state.fetch).not.toHaveBeenCalled();
    state.fetch.mockResolvedValue(
      new Response("", {
        status: 404,
        headers: { "X-Tokamak-Organization-Id": "42" },
      }),
    );
    await expect(service().byExecution(id)).rejects.toThrow(
      "not found in this organization",
    );
  });
  it("keeps correlation literal, validates the joined IDs, and reports truncation", async () => {
    state.fetch.mockResolvedValue(
      response({
        data: [{ id, billing_status: "pending", client_request_id: "a&b" }],
        has_more: true,
      }),
    );
    expect(await service().byCorrelation(" a&b ")).toMatchObject({
      hasMore: true,
    });
    expect(state.fetch.mock.calls[0][0]).toContain(
      "client_request_id=a%26b&limit=50",
    );
    state.fetch.mockResolvedValue(
      response({
        data: [{ id, billing_status: "pending", client_request_id: "other" }],
        has_more: false,
      }),
    );
    await expect(service().byCorrelation("a&b")).rejects.toThrow(
      "did not match",
    );
  });
  it.each([
    "org",
    "user",
    "switching",
  ] as const)("rejects a late response after %s changes", async (field) => {
    let release!: (response: Response) => void;
    state.fetch.mockReturnValue(
      new Promise<Response>((resolve) => {
        release = resolve;
      }),
    );
    const pending = service().byExecution(id);
    if (field === "org") state.org = 99;
    if (field === "user") state.user = "8";
    if (field === "switching") state.switching = true;
    release(response({ data: { id, billing_status: "final" } }));
    await expect(pending).rejects.toThrow("Organization or account changed");
  });
  it("refuses an already stale identity without a network call", async () => {
    state.org = 99;
    await expect(service().byExecution(id)).rejects.toThrow(
      "Organization or account changed",
    );
    expect(state.fetch).not.toHaveBeenCalled();
  });
  it.each([
    null,
    "99",
    "42,99",
    "invalid",
  ])("rejects unverified server organization %s", async (org) => {
    state.fetch.mockResolvedValue(
      new Response(JSON.stringify({ data: { id, billing_status: "final" } }), {
        headers: org ? { "X-Tokamak-Organization-Id": org } : {},
      }),
    );
    await expect(service().byExecution(id)).rejects.toThrow("Cannot verify");
  });
});
