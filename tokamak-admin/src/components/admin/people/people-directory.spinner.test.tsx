// @vitest-environment jsdom
//
// Re-applying the selection a filter already holds (the same
// organization, the same status) yields the same search, so no load runs.
// The spinner used to go up anyway and nothing lowered it.
import { useState } from "react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { validatePeopleSearch, type PeopleSearch } from "@/lib/people-filters";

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
  org_teams: [],
};

const acme = { id: 1, public_id: "org_acme", name: "Acme Labs", slug: "acme", archived: false };

const list = vi.fn(async () => ({ data: [person], total: 1, window: { start: "", end: "" } }));

vi.mock("@/services/people-service", () => ({
  peopleService: {
    list: (...args: unknown[]) => list(...(args as [])),
    stats: vi.fn(async () => ({
      total: 1, active_today: 0, idle_14d: 0, never_requested: 0, never_logged_in: 0, errors_24h: 0,
    })),
    platformRoles: vi.fn(async () => ["owner", "admin", "member"]),
    searchOrganizations: vi.fn(async () => [acme]),
    orgTeams: vi.fn(async () => []),
  },
}));

vi.mock("@/services/admin-service", () => ({ userManagementService: {} }));

import { PeopleDirectory } from "./people-directory";

beforeAll(() => {
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.releasePointerCapture ??= () => {};
  Element.prototype.scrollIntoView ??= () => {};
});

afterEach(() => {
  cleanup();
  list.mockClear();
});

function Harness({ initial, writes }: { initial: PeopleSearch; writes: PeopleSearch[] }) {
  const [search, setSearch] = useState<PeopleSearch>(initial);
  return (
    <PeopleDirectory
      search={search}
      onSearchChange={(next) => {
        const validated = validatePeopleSearch(next as Record<string, unknown>);
        writes.push(validated);
        setSearch(validated);
      }}
    />
  );
}

describe("People spinner on a filter change that changes nothing", () => {
  it("re-selecting the organization already filtered on leaves no spinner", async () => {
    const user = userEvent.setup();
    const writes: PeopleSearch[] = [];
    render(<Harness initial={{ org: "org_acme" }} writes={writes} />);
    await screen.findByText("Ava Chen");
    const loads = list.mock.calls.length;

    await user.click(screen.getByRole("button", { name: /Organization/ }));
    await user.click(await screen.findByRole("option", { name: /Acme Labs/ }));

    expect(writes).toEqual([]);
    expect(screen.queryByText("Loading the directory…")).toBeNull();
    expect(screen.getByText("Ava Chen")).toBeTruthy();
    expect(list.mock.calls.length).toBe(loads);
  });

  it("re-choosing the status already shown leaves no spinner", async () => {
    const writes: PeopleSearch[] = [];
    render(<Harness initial={{}} writes={writes} />);
    await screen.findByText("Ava Chen");

    fireEvent.change(screen.getByDisplayValue("All accounts"), { target: { value: "" } });

    expect(writes).toEqual([]);
    expect(screen.queryByText("Loading the directory…")).toBeNull();
    expect(screen.getByText("Ava Chen")).toBeTruthy();
  });

  it("a real change still raises the spinner and loads", async () => {
    const writes: PeopleSearch[] = [];
    render(<Harness initial={{}} writes={writes} />);
    await screen.findByText("Ava Chen");
    const loads = list.mock.calls.length;

    fireEvent.change(screen.getByDisplayValue("All accounts"), { target: { value: "false" } });

    expect(writes).toEqual([{ status: "suspended" }]);
    await screen.findByText("Ava Chen");
    expect(list.mock.calls.length).toBe(loads + 1);
  });
});
