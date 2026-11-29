import { beforeEach, describe, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { MyBudgets } from "./my-budgets";

const state = vi.hoisted(() => ({
  user: null as { id: string } | null,
  activeOrganizationId: null as number | null,
  isLoading: false,
  organizationsLoaded: false,
  lastError: null as string | null,
  organizations: [] as { id: number; name: string }[],
}));

vi.mock("@/stores/auth-store", () => ({
  useAuth: (selector: (value: typeof state) => unknown) => selector(state),
}));
vi.mock("@/stores/organization-store", () => ({
  useOrganizationStore: (selector: (value: typeof state) => unknown) => selector(state),
}));

describe("budget scope availability", () => {
  beforeEach(() => {
    state.user = { id: "7" };
    state.activeOrganizationId = null;
    state.isLoading = false;
    state.organizationsLoaded = false;
    state.lastError = null;
  });

  it("shows unavailable when identity is absent", () => {
    state.user = null;
    state.activeOrganizationId = 42;
    const html = renderToStaticMarkup(<MyBudgets />);
    expect(html).toContain("Budgets are unavailable without a signed-in account.");
    expect(html).not.toContain('data-slot="skeleton"');
  });

  it("shows unavailable when no organization resolves", () => {
    state.organizationsLoaded = true;
    const html = renderToStaticMarkup(<MyBudgets />);
    expect(html).toContain("Budgets are unavailable without an active organization.");
    expect(html).not.toContain('data-slot="skeleton"');
    expect(html).not.toContain("No budget applies");
  });

  it("keeps the skeleton while the organization is loading", () => {
    state.isLoading = true;
    const html = renderToStaticMarkup(<MyBudgets />);
    expect(html).toContain('data-slot="skeleton"');
    expect(html).not.toContain('role="alert"');
  });

  it("keeps the skeleton before the first organization lookup starts", () => {
    const html = renderToStaticMarkup(<MyBudgets />);
    expect(html).toContain('data-slot="skeleton"');
    expect(html).not.toContain('role="alert"');
  });

  it("shows unavailable after organization lookup failure", () => {
    state.lastError = "Organization service unavailable";
    const html = renderToStaticMarkup(<MyBudgets />);
    expect(html).toContain("Budgets are unavailable without an active organization.");
    expect(html).not.toContain('data-slot="skeleton"');
  });
});
