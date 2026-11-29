import { beforeEach, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (url: string) => fetchJsonWithAuth(url) }));

import { useOrgFeaturesStore } from "./org-features-store";

beforeEach(() => {
  fetchJsonWithAuth.mockReset().mockResolvedValue({ organization_id: 7, features: { insights: true } });
  useOrgFeaturesStore.getState().reset();
});

it("waits for the active organization instead of reading features for none", async () => {
  await useOrgFeaturesStore.getState().load(undefined);
  await useOrgFeaturesStore.getState().load(null, true);
  await useOrgFeaturesStore.getState().load(0);
  expect(fetchJsonWithAuth).not.toHaveBeenCalled();
});

it("reads an organization's features once while a read is in flight or cached", async () => {
  await Promise.all([useOrgFeaturesStore.getState().load(7), useOrgFeaturesStore.getState().load(7)]);
  await useOrgFeaturesStore.getState().load(7);
  expect(fetchJsonWithAuth).toHaveBeenCalledTimes(1);
  expect(useOrgFeaturesStore.getState().byOrg["7"]).toEqual({ organizationId: 7, features: { insights: true } });
  await useOrgFeaturesStore.getState().load(7, true);
  expect(fetchJsonWithAuth).toHaveBeenCalledTimes(2);
});

it("files the boot prefetch under the organization the server names, and a keyed load joins it", async () => {
  const prefetch = useOrgFeaturesStore.getState().prefetchActive();
  // The organization list answers while the prefetch is still in flight.
  await Promise.all([useOrgFeaturesStore.getState().load(7), prefetch]);
  expect(fetchJsonWithAuth).toHaveBeenCalledTimes(1);
  expect(useOrgFeaturesStore.getState().byOrg["7"]).toEqual({ organizationId: 7, features: { insights: true } });
});

it("reads again when the prefetch answered for a different organization", async () => {
  fetchJsonWithAuth.mockResolvedValueOnce({ organization_id: 8, features: { insights: false } });
  const prefetch = useOrgFeaturesStore.getState().prefetchActive();
  await Promise.all([useOrgFeaturesStore.getState().load(7), prefetch]);
  expect(fetchJsonWithAuth).toHaveBeenCalledTimes(2);
  expect(useOrgFeaturesStore.getState().byOrg["8"]?.features).toEqual({ insights: false });
  expect(useOrgFeaturesStore.getState().byOrg["7"]?.features).toEqual({ insights: true });
});

it("keeps nothing from a prefetch with no active organization or a failed one", async () => {
  fetchJsonWithAuth.mockResolvedValueOnce({ organization_id: 0, features: {} });
  expect(await useOrgFeaturesStore.getState().prefetchActive()).toBeNull();
  fetchJsonWithAuth.mockRejectedValueOnce(new Error("503"));
  expect(await useOrgFeaturesStore.getState().prefetchActive()).toBeNull();
  expect(useOrgFeaturesStore.getState().byOrg).toEqual({});
  expect(useOrgFeaturesStore.getState().errors).toEqual({});
  await useOrgFeaturesStore.getState().load(7);
  expect(useOrgFeaturesStore.getState().byOrg["7"]?.features).toEqual({ insights: true });
});

it("drops a prefetch that answers after the store was reset", async () => {
  let answer: (v: unknown) => void = () => {};
  fetchJsonWithAuth.mockReturnValueOnce(new Promise((r) => { answer = r; }));
  const prefetch = useOrgFeaturesStore.getState().prefetchActive();
  useOrgFeaturesStore.getState().reset();
  answer({ organization_id: 7, features: { insights: true } });
  expect(await prefetch).toBeNull();
  expect(useOrgFeaturesStore.getState().byOrg).toEqual({});
});
