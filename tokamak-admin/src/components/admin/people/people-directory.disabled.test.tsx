// @vitest-environment jsdom
// Owner decision (2026-11-24): with an organization filter, members
// disabled in that organization are hidden unless "Show disabled" is on. The
// toggle lives in the URL and reaches the API as include_disabled; a shown
// disabled member is marked "Disabled in <org>".
import { useState } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";

import { validatePeopleSearch, type PeopleSearch } from "@/lib/people-filters";

import type { Person, PersonListParams } from "@/services/people-service";

vi.mock("@tanstack/react-router", () => ({
  useNavigate: () => vi.fn(),
}));

vi.mock("@/stores/auth-store", () => ({
  useAuth: (select: (s: { startImpersonation: () => void }) => unknown) =>
    select({ startImpersonation: vi.fn() }),
}));

function person(id: string, name: string, disabled: boolean): Person {
  return {
    id,
    email: `${name.toLowerCase()}@example.com`,
    name,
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
    org_count: 1,
    primary_org_is_personal: false,
    platform_roles: [],
    memberships: [
      { organization_id: 1, public_id: "org_acme", name: "Acme Labs", role: "member", is_personal: false, is_owner: false },
    ],
    org_teams: [],
    org_disabled: disabled,
    org_disabled_at: disabled ? "2026-11-24T03:00:00Z" : undefined,
  };
}

const ava = person("7", "Ava", false);
const dmitri = person("8", "Dmitri", true);

// The fake backend: disabled members only with includeDisabled.
const list = vi.fn(async (params: PersonListParams) => {
  const rows = params.includeDisabled ? [ava, dmitri] : [ava];
  return { data: rows, total: rows.length, window: { start: "", end: "" } };
});

vi.mock("@/services/people-service", () => ({
  peopleService: {
    list: (params: PersonListParams) => list(params),
    stats: vi.fn(async () => ({
      total: 2, active_today: 0, idle_14d: 0, never_requested: 0, never_logged_in: 0, errors_24h: 0,
    })),
    platformRoles: vi.fn(async () => ["owner", "admin", "member"]),
    searchOrganizations: vi.fn(async () => []),
    orgTeams: vi.fn(async () => []),
  },
}));

vi.mock("@/services/admin-service", () => ({ userManagementService: {} }));

import { PeopleDirectory } from "./people-directory";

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

describe("Show disabled on an organization-filtered People list", () => {
  it("is hidden by default, toggles through the URL and marks the disabled row", async () => {
    const writes: PeopleSearch[] = [];
    render(<Harness initial={{ org: "org_acme" }} writes={writes} />);
    await screen.findByText("Ava");
    expect(screen.queryByText("Dmitri")).toBeNull();
    expect(list.mock.calls.at(-1)?.[0].includeDisabled).toBeUndefined();

    const toggle = screen.getByRole("button", { name: "Show disabled" });
    expect(toggle.getAttribute("aria-pressed")).toBe("false");
    fireEvent.click(toggle);

    expect(writes.at(-1)).toEqual({ org: "org_acme", show_disabled: true });
    await screen.findByText("Dmitri");
    expect(list.mock.calls.at(-1)?.[0].includeDisabled).toBe(true);
    expect(screen.getByRole("button", { name: "Show disabled" }).getAttribute("aria-pressed")).toBe("true");
    // Exactly one marker, on Dmitri's row, naming the organization.
    const markers = screen.getAllByText("Disabled in Acme Labs");
    expect(markers).toHaveLength(1);
    expect(markers[0].closest("tr")?.textContent).toContain("Dmitri");

    fireEvent.click(screen.getByRole("button", { name: "Show disabled" }));
    expect(writes.at(-1)).toEqual({ org: "org_acme" });
    await screen.findByText("Ava");
    expect(screen.queryByText("Dmitri")).toBeNull();
  });

  it("opens from a shared link with Show disabled on", async () => {
    render(<Harness initial={validatePeopleSearch({ org: "org_acme", show_disabled: "true" })} writes={[]} />);
    await screen.findByText("Dmitri");
    expect(screen.getByText("Disabled in Acme Labs")).toBeTruthy();
  });

  it("offers no toggle without an organization", async () => {
    render(<Harness initial={{}} writes={[]} />);
    await screen.findByText("Ava");
    expect(screen.queryByRole("button", { name: "Show disabled" })).toBeNull();
  });
});
