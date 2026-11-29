// @vitest-environment jsdom
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { OrganizationPeopleSettings, PEOPLE_ADMIN_ONLY } from "./organization-people-settings";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { usePlatformRbacStore } from "@/stores/platform-rbac-store";

// Organization settings › People rendered in jsdom with the services
// and the Radix primitives replaced by plain elements, so the test drives the
// page's own logic: who sees the tab, which rows are locked, and which
// endpoint each action calls.

const mocks = vi.hoisted(() => ({
  listMembers: vi.fn(), listSuspended: vi.fn(), upsert: vi.fn(), remove: vi.fn(), disable: vi.fn(), enable: vi.fn(),
  teams: vi.fn(), canAdmin: { value: true }, success: vi.fn(), error: vi.fn(), info: vi.fn(),
}));

vi.mock("@/services/admin-service", async (original) => ({
  ...await original<typeof import("@/services/admin-service")>(),
  organizationActiveService: {
    listMembers: mocks.listMembers, listSuspendedMembers: mocks.listSuspended, upsertMember: mocks.upsert,
    removeMember: mocks.remove, disableMember: mocks.disable, enableMember: mocks.enable,
  },
  organizationTeamsService: { list: mocks.teams },
}));
vi.mock("@/stores/platform-rbac-store", async (original) => ({
  ...await original<typeof import("@/stores/platform-rbac-store")>(),
  useOrgPermission: () => mocks.canAdmin.value,
}));
vi.mock("@/stores/org-features-store", async (original) => ({
  ...await original<typeof import("@/stores/org-features-store")>(),
  useOrgFeatures: () => ({ features: {} }),
  useOrgFeaturesStore: (sel: (s: { load: () => Promise<void> }) => unknown) => sel({ load: async () => {} }),
}));
vi.mock("@tanstack/react-router", async (original) => ({
  ...await original<typeof import("@tanstack/react-router")>(),
  Link: ({ children, to }: { children: ReactNode; to: string }) => <a href={to}>{children}</a>,
}));
vi.mock("@tokamak/ui", async (original) => {
  const actual = await original<typeof import("@tokamak/ui")>();
  const childrenOnly = ({ children }: { children?: ReactNode }) => <>{children}</>;
  return {
    ...actual,
    toast: { success: mocks.success, error: mocks.error, info: mocks.info },
    Dialog: childrenOnly, DialogContent: childrenOnly, DialogHeader: childrenOnly, DialogFooter: childrenOnly,
    DialogTitle: ({ children }: { children: ReactNode }) => <h2>{children}</h2>, DialogDescription: childrenOnly,
    Tooltip: childrenOnly, TooltipTrigger: childrenOnly, TooltipProvider: childrenOnly,
    TooltipContent: ({ children }: { children: ReactNode }) => <span data-tooltip="">{children}</span>,
    DropdownMenu: childrenOnly, DropdownMenuTrigger: () => null, DropdownMenuSeparator: () => null,
    DropdownMenuContent: ({ children }: { children: ReactNode }) => <div role="menu">{children}</div>,
    DropdownMenuItem: ({ children, onSelect, disabled, asChild }: { children: ReactNode; onSelect?: () => void; disabled?: boolean; asChild?: boolean }) =>
      asChild ? <>{children}</> : <button type="button" role="menuitem" disabled={disabled} onClick={() => onSelect?.()}>{children}</button>,
    Select: ({ value, onValueChange, children, disabled }: { value: string; onValueChange: (v: string) => void; children: ReactNode; disabled?: boolean }) =>
      <select value={value} disabled={disabled} onChange={(e) => onValueChange(e.target.value)}>{children}</select>,
    SelectTrigger: ({ "aria-label": label }: { "aria-label"?: string }) => <span data-select-label={label} />,
    SelectValue: () => null, SelectContent: childrenOnly,
    SelectItem: ({ value, children, disabled }: { value: string; children: ReactNode; disabled?: boolean }) => <option value={value} disabled={disabled}>{children}</option>,
    RadioGroup: ({ children, onValueChange }: { children: ReactNode; onValueChange: (v: string) => void }) =>
      <div onChange={(e) => onValueChange((e.target as HTMLInputElement).value)}>{children}</div>,
    RadioGroupItem: ({ value, disabled }: { value: string; disabled?: boolean }) => <input type="radio" name="mode" value={value} disabled={disabled} />,
    Checkbox: ({ checked, onCheckedChange }: { checked: boolean; onCheckedChange: (v: boolean) => void }) =>
      <input type="checkbox" checked={checked} onChange={(e) => onCheckedChange(e.target.checked)} />,
  };
});

const org = { id: 42, public_id: "org_example", name: "Acme", active: true };
const team = (id: number, name: string, pathIds: number[], pathNames: string[]) => ({
  id: `team_${id}`, internal_id: id, organization_id: 42, name, slug: name.toLowerCase(), description: "", owner_id: 1,
  member_count: 1, archived: false, created_at: "", parent_id: pathIds.length > 1 ? pathIds[pathIds.length - 2] : null,
  kind_id: 1, kind: null, depth: pathIds.length - 1, path_ids: pathIds, path_names: pathNames, path_slug: "",
  children_count: 0, descendant_member_count: 0,
});
const teams = [team(10, "Engineering", [10], ["Engineering"]), team(11, "Research", [10, 11], ["Engineering", "Research"]), team(20, "Support", [20], ["Support"])];
const place = (id: number, name: string, path: string) => ({ id, public_id: `team_${id}`, name, path });
const row = (userId: number, name: string, role: OrganizationMember["role"], extra: Partial<OrganizationMember> = {}): OrganizationMember => ({
  id: `om_${userId}`, internal_id: userId, organization_id: 42, user_id: userId, role, name, email: `${name.toLowerCase()}@example.com`,
  joined_at: "", created_at: "", updated_at: "", disabled_at: null, teams: [], ...extra,
});
const roster = [
  row(1, "Olive", "admin", { is_owner: true, teams: [place(10, "Engineering", "Engineering")] }),
  row(2, "Ava", "admin", { teams: [place(10, "Engineering", "Engineering")] }),
  row(3, "Ada", "admin"),
  row(5, "Carla", "member", { teams: [place(11, "Research", "Engineering / Research")] }),
  row(6, "Finn", "member", { teams: [place(20, "Support", "Support")] }),
  row(7, "Dmitri", "member", { disabled_at: "2026-11-20T00:00:00Z" }),
];

let root: Root;
let host: HTMLDivElement;

// A real login stores the identity provider's subject as the auth-store user
// id (a Keycloak UUID), never the numeric user id. Core marks the caller's
// roster row is_self; the page must find "me" through that.
const IDP_SUBJECT = "5f0c2b1e-8d4a-4c6e-9b7f-2a1d3e4f5a6b";
async function render(asUser: number, rows: OrganizationMember[] = roster) {
  useAuth.setState({ user: { id: IDP_SUBJECT, name: "Caller", email: "caller@example.com" } });
  mocks.listMembers.mockResolvedValue({ data: rows.map((r) => ({ ...r, is_self: r.user_id === asUser })) });
  await act(async () => root.render(<OrganizationPeopleSettings />));
  await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
}
const personRow = (id: number) => host.querySelector(`[data-testid="person-${id}"]`) as HTMLElement | null;
const shownIds = () => [...host.querySelectorAll("[data-testid^=person-]")].map((el) => Number(el.getAttribute("data-testid")!.slice(7)));
async function menuItem(id: number, label: string) {
  const btn = [...personRow(id)!.querySelectorAll("button[role=menuitem]")].find((b) => b.textContent === label) as HTMLButtonElement | undefined;
  expect(btn, label).toBeDefined();
  return btn!;
}
async function click(el: HTMLElement) { await act(async () => el.click()); }
async function clickText(text: string) {
  const btn = [...host.querySelectorAll("button")].find((b) => b.textContent === text);
  expect(btn, text).toBeDefined();
  await click(btn as HTMLElement);
}
async function chooseIn(select: HTMLSelectElement, value: string) {
  await act(async () => { select.value = value; select.dispatchEvent(new Event("change", { bubbles: true })); });
}

beforeEach(() => {
  vi.resetAllMocks();
  mocks.canAdmin.value = true;
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  useOrganizationStore.setState({ organizations: [org], activeOrganizationId: 42, isSwitching: false });
  usePlatformRbacStore.setState({ lastCheckedAt: Date.now(), lastError: null });
  mocks.listMembers.mockResolvedValue({ data: roster });
  mocks.listSuspended.mockResolvedValue({ data: [row(9, "Sam", "member", { suspended: true })] });
  mocks.teams.mockResolvedValue({ data: teams });
  for (const fn of [mocks.upsert, mocks.remove, mocks.disable, mocks.enable]) fn.mockResolvedValue({});
  host = document.createElement("div"); document.body.appendChild(host); root = createRoot(host);
});
afterEach(async () => { await act(async () => root.unmount()); host.remove(); });

describe("Settings › People tab visibility", () => {
  it("shows the People tab and the directory to the owner and to an admin", async () => {
    for (const user of [1, 2]) {
      await render(user);
      expect([...host.querySelectorAll("a")].map((a) => a.textContent)).toContain("People");
      expect(personRow(5)).not.toBeNull();
    }
    expect(mocks.listMembers).toHaveBeenCalledWith({ includeTeams: true });
  });
  it("hides the tab from a member and shows the notice on a deep link", async () => {
    mocks.canAdmin.value = false;
    await render(5);
    expect([...host.querySelectorAll("a")].map((a) => a.textContent)).not.toContain("People");
    expect(host.textContent).toContain(PEOPLE_ADMIN_ONLY);
    expect(mocks.listMembers).not.toHaveBeenCalled();
  });
});

describe("Settings › People rows", () => {
  it("locks admin rows for an admin with the owner-only reason, never the owner row or your own", async () => {
    await render(2);
    expect(personRow(3)!.getAttribute("aria-disabled")).toBe("true");
    expect(personRow(3)!.textContent).toContain("Only the owner can change an admin");
    expect(personRow(3)!.querySelector("select")).toBeNull();
    expect((await menuItem(3, "Disable…")).disabled).toBe(true);
    expect(personRow(1)!.getAttribute("aria-disabled")).toBe("true");
    expect(personRow(2)!.getAttribute("aria-disabled")).toBe("true");
    // A member row stays editable, and an admin cannot offer the admin role.
    expect(personRow(5)!.getAttribute("aria-disabled")).toBeNull();
    const adminOption = personRow(5)!.querySelector("option[value=admin]");
    expect(adminOption === null || (adminOption as HTMLOptionElement).disabled).toBe(true);
  });
  it("lets the owner change an admin", async () => {
    await render(1);
    expect(personRow(3)!.getAttribute("aria-disabled")).toBeNull();
    await chooseIn(personRow(3)!.querySelector("select")!, "member");
    expect(mocks.upsert).toHaveBeenCalledExactlyOnceWith(3, "member");
  });
  it("shows platform-suspended accounts read-only with their pill", async () => {
    await render(1);
    expect(personRow(9)!.textContent).toContain("Account suspended (platform)");
    expect(personRow(9)!.getAttribute("aria-disabled")).toBe("true");
  });
});

describe("Settings › People with a Keycloak login (UUID auth-store id)", () => {
  it("lets the owner edit every non-owner row although the auth-store id is not numeric", async () => {
    await render(1);
    for (const id of [2, 3, 5, 6]) expect(personRow(id)!.getAttribute("aria-disabled"), `row ${id}`).toBeNull();
    expect(host.textContent).not.toContain("Only the owner or an admin can manage people");
    expect((await menuItem(5, "Disable…")).disabled).toBe(false);
  });
  it("locks only the admin rows (and owner/self) for an admin", async () => {
    await render(2);
    expect(personRow(3)!.getAttribute("aria-disabled")).toBe("true");
    expect(personRow(5)!.getAttribute("aria-disabled")).toBeNull();
    expect(personRow(6)!.getAttribute("aria-disabled")).toBeNull();
    expect((await menuItem(6, "Remove…")).disabled).toBe(false);
  });
});

describe("Settings › People pending changes", () => {
  it("shows a distinct Pending state for a row auth has not applied and re-reads the roster", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      await render(1, roster.map((r) => (r.user_id === 5 ? { ...r, sync_state: "pending" as const } : r)));
      expect(personRow(5)!.textContent).toContain("Pending");
      expect(personRow(6)!.textContent).not.toContain("Pending");
      const before = mocks.listMembers.mock.calls.length;
      await act(async () => { vi.advanceTimersByTime(2_100); });
      expect(mocks.listMembers.mock.calls.length).toBeGreaterThan(before);
    } finally {
      vi.useRealTimers();
    }
  });
  it("tells the admin a 202 change is pending instead of done", async () => {
    await render(2);
    mocks.disable.mockResolvedValue({ pending: true });
    await click(await menuItem(5, "Disable…"));
    await clickText("Disable Carla");
    expect(mocks.info).toHaveBeenCalledWith(expect.stringContaining("pending"));
    expect(mocks.success).not.toHaveBeenCalled();
  });
});

describe("Settings › People filters", () => {
  it("filters by team including sub-teams through their ancestor paths", async () => {
    await render(1);
    const teamSelect = host.querySelector("[data-select-label=Team]")!.closest("select") ?? [...host.querySelectorAll("select")][0];
    await chooseIn(teamSelect as HTMLSelectElement, "10");
    expect(shownIds().sort()).toEqual([1, 2, 5]);
    await act(async () => (host.querySelector("input[type=checkbox]") as HTMLInputElement).click());
    expect(shownIds().sort()).toEqual([1, 2]);
  });
  it("applies a quick filter", async () => {
    await render(1);
    await clickText("Disabled");
    expect(shownIds()).toEqual([7]);
  });
});

describe("Settings › People actions call the right endpoints", () => {
  it("changes a member's role inline", async () => {
    await render(2);
    await chooseIn(personRow(5)!.querySelector("select")!, "billing_admin");
    expect(mocks.upsert).toHaveBeenCalledExactlyOnceWith(5, "billing_admin");
  });
  it("disables by default from the confirm dialog", async () => {
    await render(2);
    await click(await menuItem(5, "Disable…"));
    expect(host.textContent).toContain("Take Carla out of Acme?");
    await clickText("Disable Carla");
    expect(mocks.disable).toHaveBeenCalledExactlyOnceWith(5);
    expect(mocks.remove).not.toHaveBeenCalled();
  });
  it("removes when Remove is chosen", async () => {
    await render(2);
    await click(await menuItem(6, "Remove…"));
    await clickText("Remove Finn");
    expect(mocks.remove).toHaveBeenCalledExactlyOnceWith(6);
    expect(mocks.disable).not.toHaveBeenCalled();
  });
  it("re-enables a disabled member", async () => {
    await render(1);
    await click(await menuItem(7, "Re-enable…"));
    await clickText("Re-enable");
    expect(mocks.enable).toHaveBeenCalledExactlyOnceWith(7);
  });
  it("refuses to act after the active organization changed", async () => {
    await render(1);
    await click(await menuItem(5, "Disable…"));
    await act(async () => useOrganizationStore.setState({ isSwitching: true }));
    await clickText("Disable Carla");
    expect(mocks.disable).not.toHaveBeenCalled();
    expect(mocks.error).toHaveBeenCalled();
  });
});
