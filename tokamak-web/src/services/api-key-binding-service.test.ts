import { beforeEach, describe, expect, it, vi } from "vitest";

// Capture fetchJsonWithAuth so the URL, the method and the BODY are assertable
// without a network. Mock before importing the service.
const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args),
  fetchWithAuth: vi.fn(),
}));

import { apiKeyService } from "./admin-service";

declare const TOKAMAK_API_BASE_URL: string;

beforeEach(() => {
  fetchJsonWithAuth.mockReset().mockResolvedValue({});
});

// A BINDING IS PERMANENT: it decides which organization pays for every future
// request the key makes. These tests exist because the defect of letting
// the backend infer "the caller's active org" — is invisible to any test that
// only checks the call happened.
describe("apiKeyService.bindApiKey", () => {
  it("sends the organization id in the body when it is given", async () => {
    await apiKeyService.bindApiKey("key_1", 7);

    const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
    expect(url).toBe(`${TOKAMAK_API_BASE_URL}auth/api-keys/key_1/bind`);
    expect(init.method).toBe("POST");
    expect(JSON.parse(init.body as string)).toEqual({ organization_id: 7 });
  });

  it("sends an empty body when the caller names no organization", async () => {
    // The backend then resolves the caller's active org itself and refuses with
    // `organization_required` when that is ambiguous. Callers who KNOW which
    // organization they mean must say so — see api-keys-tab.
    await apiKeyService.bindApiKey("key_1");
    const [, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
    expect(JSON.parse(init.body as string)).toEqual({});
  });

  it("escapes the key id rather than interpolating it raw", async () => {
    await apiKeyService.bindApiKey("key/../../admin", 7);
    const [url] = fetchJsonWithAuth.mock.calls[0] as [string];
    expect(url).not.toContain("../");
  });
});
