import { beforeEach, describe, expect, it, vi } from "vitest";

// Mock the service so the store can be tested without the network.
const listMine = vi.fn();
const setActive = vi.fn();
vi.mock("@/services/organization-service", () => ({
  organizationService: {
    listMine: (signal?: AbortSignal) => listMine(signal),
    setActive: (id: number) => setActive(id),
  },
}));

import { useOrganizationStore } from "./organization-store";

// Stubs for the browser globals the store touches on switch (node test env).
const removeItem = vi.fn();
const assign = vi.fn();

beforeEach(() => {
  listMine.mockReset();
  setActive.mockReset().mockResolvedValue({ active_organization_id: 0 });
  removeItem.mockReset();
  assign.mockReset();
  vi.stubGlobal("localStorage", { removeItem, getItem: vi.fn(), setItem: vi.fn() });
  vi.stubGlobal("window", { location: { assign } });
  useOrganizationStore.getState().reset();
});

describe("organization-store.fetchOrganizations", () => {
  it("passes repair cancellation to the membership service", async () => {
    listMine.mockResolvedValue({ data: [] });
    const controller = new AbortController();
    await useOrganizationStore.getState().fetchOrganizations(false, controller.signal);
    expect(listMine).toHaveBeenCalledWith(controller.signal);
  });
  it("makes concurrent route loaders await the same organization response", async () => {
    let resolve!: (value: unknown) => void;
    listMine.mockReturnValue(new Promise((done) => { resolve = done; }));
    const first = useOrganizationStore.getState().fetchOrganizations();
    let secondDone = false;
    const second = useOrganizationStore.getState().fetchOrganizations().then(() => { secondDone = true; });
    await Promise.resolve();
    expect(secondDone).toBe(false);
    resolve({ data: [{ id: 9, name: "Current", active: true }] });
    await Promise.all([first, second]);
    expect(listMine).toHaveBeenCalledTimes(1);
    expect(useOrganizationStore.getState().activeOrganizationId).toBe(9);
  });

  it("ignores the previous identity's late organization list", async () => {
    let resolve!: (value: unknown) => void;
    listMine.mockReturnValueOnce(new Promise((done) => { resolve = done; }));
    const old = useOrganizationStore.getState().fetchOrganizations();
    useOrganizationStore.getState().reset();
    listMine.mockResolvedValueOnce({ data: [{ id: 9, name: "New identity", active: true }] });
    await useOrganizationStore.getState().fetchOrganizations();
    resolve({ data: [{ id: 1, name: "Old identity", active: true }] });
    await old;
    expect(useOrganizationStore.getState().activeOrganizationId).toBe(9);
  });
  it("populates the list and derives the active org from the active flag", async () => {
    listMine.mockResolvedValue({
      data: [
        { id: 1, public_id: "org_tok", name: "Tokamak", active: false },
        { id: 9, public_id: "org_han", name: "Hansung University", active: true },
      ],
    });

    await useOrganizationStore.getState().fetchOrganizations();

    const state = useOrganizationStore.getState();
    expect(state.organizations).toHaveLength(2);
    expect(state.activeOrganizationId).toBe(9);
    expect(state.lastError).toBeNull();
  });

  it("falls back to the first org when none is flagged active", async () => {
    listMine.mockResolvedValue({
      data: [
        { id: 1, public_id: "org_tok", name: "Tokamak", active: false },
        { id: 9, public_id: "org_han", name: "Hansung University", active: false },
      ],
    });

    await useOrganizationStore.getState().fetchOrganizations();

    expect(useOrganizationStore.getState().activeOrganizationId).toBe(1);
  });

  it("does not refetch once loaded unless forced", async () => {
    listMine.mockResolvedValue({ data: [{ id: 1, public_id: "o", name: "O", active: true }] });

    await useOrganizationStore.getState().fetchOrganizations();
    await useOrganizationStore.getState().fetchOrganizations(); // cached
    expect(listMine).toHaveBeenCalledTimes(1);

    await useOrganizationStore.getState().fetchOrganizations(true); // forced
    expect(listMine).toHaveBeenCalledTimes(2);
  });

  it("records an error and leaves the list empty on failure", async () => {
    listMine.mockRejectedValue(new Error("boom"));

    await useOrganizationStore.getState().fetchOrganizations();

    const state = useOrganizationStore.getState();
    expect(state.organizations).toHaveLength(0);
    expect(state.activeOrganizationId).toBeNull();
    expect(state.lastError).toBe("boom");
  });
});

describe("organization-store.switchOrganization", () => {
  it("preserves the onboarding destination while reloading scoped state", async () => {
    await useOrganizationStore.getState().switchOrganization(9, { returnTo: "/account?tab=keys" });
    expect(setActive).toHaveBeenCalledWith(9);
    expect(assign).toHaveBeenCalledWith("/account?tab=keys");
  });

  it("rejects an external switch destination", async () => {
    await useOrganizationStore.getState().switchOrganization(9, { returnTo: "//outside.example" });
    expect(assign).toHaveBeenCalledWith("/");
  });

  beforeEach(() => {
    useOrganizationStore.setState({
      organizations: [
        { id: 1, public_id: "org_tok", name: "Tokamak", active: true },
        { id: 9, public_id: "org_han", name: "Hansung University", active: false },
      ],
      activeOrganizationId: 1,
    });
  });

  it("calls setActive and reloads to /", async () => {
    await useOrganizationStore.getState().switchOrganization(9);

    expect(setActive).toHaveBeenCalledWith(9);
    expect(assign).toHaveBeenCalledWith("/");
  });

  it("does not reload a different identity when an earlier switch finishes", async () => {
    let resolve!: (value: unknown) => void;
    setActive.mockReturnValueOnce(new Promise((done) => { resolve = done; }));
    const pending = useOrganizationStore.getState().switchOrganization(9);
    useOrganizationStore.getState().reset();
    resolve({ active_organization_id: 9 });
    await pending;
    expect(assign).not.toHaveBeenCalled();
    expect(useOrganizationStore.getState().activeOrganizationId).toBeNull();
  });

  it("is a no-op when switching to the already-active org", async () => {
    await useOrganizationStore.getState().switchOrganization(1);

    expect(setActive).not.toHaveBeenCalled();
    expect(assign).not.toHaveBeenCalled();
  });

  it("surfaces the error and does not reload when setActive fails", async () => {
    setActive.mockRejectedValue(new Error("forbidden"));

    await expect(useOrganizationStore.getState().switchOrganization(9)).rejects.toThrow("forbidden");

    expect(assign).not.toHaveBeenCalled();
    expect(useOrganizationStore.getState().lastError).toBe("forbidden");
    expect(useOrganizationStore.getState().isSwitching).toBe(false);
  });
});

describe("organization-store.adoptOrganizations", () => {
  it("stores a list the caller already read as fetchOrganizations would", () => {
    useOrganizationStore.getState().adoptOrganizations([
      { id: 3, public_id: "o3", name: "Three", active: false },
      { id: 4, public_id: "o4", name: "Four", active: true },
    ]);
    const state = useOrganizationStore.getState();
    expect(state.organizationsLoaded).toBe(true);
    expect(state.activeOrganizationId).toBe(4);
    expect(state.lastError).toBeNull();
    expect(listMine).not.toHaveBeenCalled();
  });
});
