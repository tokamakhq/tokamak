// @vitest-environment jsdom
//
// With one search result the row ⋮ menu was cut off by the table's
// scroller. The menu must now render in a portal under <body>, outside the
// overflow container, so no ancestor can clip it.
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import type { Person } from "@/services/people-service";

vi.mock("@tanstack/react-router", () => ({
  useNavigate: () => vi.fn(),
}));

vi.mock("@/stores/auth-store", () => ({
  useAuth: (select: (s: { startImpersonation: () => void }) => unknown) =>
    select({ startImpersonation: vi.fn() }),
}));

const person: Person = {
  id: "7",
  email: "ava.chen@example.com",
  name: "Ava Chen",
  object: "user",
  is_admin: false,
  enabled: true,
  created_at: "2026-11-01T00:00:00Z",
  updated_at: "2026-11-01T00:00:00Z",
  last_activity: {},
  login_count: 0,
  usage: { requests: 0, tokens: 0, prompt_tokens: 0, output_tokens: 0, cost_usd: 0, active_days: 0 },
  errors: { total: 0, failed: 0, rate: 0, window_hours: 24 },
  keys: { total: 0, live: 0, known: true },
  live_sessions: 0,
  org_count: 0,
  primary_org_is_personal: false,
  platform_roles: [],
  memberships: [
    { organization_id: 1, public_id: "org_acme", name: "Acme Labs", role: "admin", is_personal: false, is_owner: false },
  ],
  org_teams: [{ id: 11, public_id: "team_eng", name: "Research", path: "Engineering / Research" }],
};

vi.mock("@/services/people-service", () => ({
  peopleService: {
    list: vi.fn(async () => ({ data: [person], total: 1, window: { start: "", end: "" } })),
    stats: vi.fn(async () => ({
      total: 1, active_today: 0, idle_14d: 0, never_requested: 0, never_logged_in: 0, errors_24h: 0,
    })),
    platformRoles: vi.fn(async () => ["owner", "admin", "member"]),
    searchOrganizations: vi.fn(async () => []),
    orgTeams: vi.fn(async () => []),
  },
}));

vi.mock("@/services/admin-service", () => ({ userManagementService: {} }));

import { PeopleDirectory } from "./people-directory";

beforeAll(() => {
  // Radix positions with ResizeObserver and pointer capture, which jsdom lacks.
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.releasePointerCapture ??= () => {};
  Element.prototype.scrollIntoView ??= () => {};
});

afterEach(() => cleanup());

describe("People row menu", () => {
  it("renders its items in a body portal, outside the table scroller", async () => {
    const user = userEvent.setup();
    render(<PeopleDirectory search={{}} onSearchChange={() => {}} />);

    const trigger = await screen.findByRole("button", { name: "Row actions" });
    const scroller = trigger.closest(".overflow-x-auto");
    expect(scroller).not.toBeNull();

    await user.click(trigger);

    const menu = await screen.findByRole("menu");
    const items = within(menu).getAllByRole("menuitem").map((el) => el.textContent?.trim());
    expect(items).toEqual([
      "Open person page",
      "Suspend account",
      "Make platform admin",
      "Impersonate",
    ]);
    expect(document.body.contains(menu)).toBe(true);
    expect(scroller!.contains(menu)).toBe(false);
    // Nothing between the menu and <body> clips it.
    expect(menu.closest(".overflow-x-auto, .overflow-hidden")).toBeNull();

    // Esc closes it (Radix keyboard handling, no hand-rolled backdrop).
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("menu")).toBeNull();
  });
});

describe("People columns", () => {
  it("shows the Platform role column always and Teams only with an organization", async () => {
    const { unmount } = render(<PeopleDirectory search={{}} onSearchChange={() => {}} />);
    await screen.findByRole("button", { name: "Row actions" });
    const headers = () => screen.getAllByRole("columnheader").map((h) => h.textContent?.trim());
    expect(headers()).toContain("Platform role");
    expect(headers()).not.toContain("Teams");
    unmount();

    render(<PeopleDirectory search={{ org: "org_acme" }} onSearchChange={() => {}} />);
    await screen.findByRole("button", { name: "Row actions" });
    expect(headers()).toContain("Teams");
    expect(headers()).toContain("Organization · role");
    expect(screen.getByText("Engineering › Research")).toBeTruthy();
    expect(screen.getByText("Admin")).toBeTruthy();
  });
});
