// @vitest-environment jsdom
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { OrganizationMcpTokens } from "../mcp/organization-tokens";
import { ApplicationsSettings } from "./applications-settings";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";

const mocks = vi.hoisted(() => ({ apps: vi.fn(), tokens: vi.fn(), createMcp: vi.fn(), createDirectory: vi.fn(), toggle: vi.fn(), grant: vi.fn(), delegations: vi.fn(), success: vi.fn(), error: vi.fn() }));
vi.mock("@/services/applications-service", async (original) => ({
  ...await original<typeof import("@/services/applications-service")>(),
  applicationsService: { organization: mocks.apps, createDirectoryToken: mocks.createDirectory, setEnabled: mocks.toggle, createDelegation: mocks.grant, delegations: mocks.delegations },
}));
vi.mock("@/services/mcp-service", async (original) => ({
  ...await original<typeof import("@/services/mcp-service")>(),
  mcpService: { serviceTokens: mocks.tokens, createServiceToken: mocks.createMcp },
}));
vi.mock("@/stores/platform-rbac-store", async (original) => ({
  ...await original<typeof import("@/stores/platform-rbac-store")>(), useOrgPermission: () => true,
}));
vi.mock("@tokamak/ui", async (original) => {
  const actual = await original<typeof import("@tokamak/ui")>();
  const childrenOnly = ({ children }: { children: ReactNode }) => <>{children}</>;
  return { ...actual, toast: { success: mocks.success, error: mocks.error },
    Dialog: childrenOnly, DialogContent: childrenOnly, DialogTitle: childrenOnly, DialogDescription: childrenOnly,
    Select: ({ value, onValueChange, children }: { value: string; onValueChange: (value: string) => void; children: ReactNode }) => <select value={value} onChange={(e) => onValueChange(e.target.value)}><option value="">Choose</option>{children}</select>,
    SelectTrigger: () => null, SelectContent: childrenOnly,
    SelectItem: ({ value, children }: { value: string; children: ReactNode }) => <option value={value}>{children}</option>,
    Switch: ({ checked, onCheckedChange, ...props }: { checked: boolean; onCheckedChange: (checked: boolean) => void }) => <input {...props} type="checkbox" checked={checked} onChange={(e) => onCheckedChange(e.target.checked)} />,
  };
});
const org = { id: 42, public_id: "org_example", name: "Example", active: true };
const app = { id: "example-app", name: "Example app", client_id: "example-app", enabled: true };
const response = { organization_id: 42, applications: [app], directory_tokens: [] };
let root: Root;
let host: HTMLDivElement;
function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}
async function click(text: string) {
  const button = [...host.querySelectorAll("button")].find((el) => el.textContent === text);
  expect(button, text).toBeDefined();
  await act(async () => button!.click());
}
async function fillName() {
  const input = host.querySelector("#mcp-token-name")!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "synthetic-token");
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}
async function choose(value: string) {
  const select = host.querySelector("select")!;
  await act(async () => { select.value = value; select.dispatchEvent(new Event("change", { bubbles: true })); });
}
async function submit() {
  await act(async () => { host.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })); });
}
async function switchOrg() {
  await act(async () => useOrganizationStore.setState({ organizations: [{ ...org, id: 43, public_id: "org_other" }], activeOrganizationId: 43 }));
}
beforeEach(() => {
  vi.resetAllMocks();
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  useAuth.setState({ user: { id: "usr_example", name: "Example", email: "user@example.test" } });
  useOrganizationStore.setState({ organizations: [org], activeOrganizationId: 42, isSwitching: false });
  mocks.apps.mockResolvedValue(response);
  mocks.tokens.mockResolvedValue({ tokens: [], issuable_scopes: ["tokamak.usage.read"] });
  mocks.delegations.mockResolvedValue({ available: [], delegations: [] });
  host = document.createElement("div"); document.body.appendChild(host); root = createRoot(host);
});
afterEach(async () => { await act(async () => root.unmount()); host.remove(); });

async function openMcp() {
  await act(async () => root.render(<OrganizationMcpTokens organizationId={42} />));
  await click("Create MCP token");
  await fillName();
}

describe("MCP token creation", () => {
  it("blocks direct submission during loading/failure, retries, then preserves the selected application", async () => {
    const list = deferred<typeof response>();
    mocks.apps.mockReturnValueOnce(list.promise);
    await openMcp();
    await submit(); expect(mocks.createMcp).not.toHaveBeenCalled();
    await act(async () => list.reject(new Error("synthetic 503")));
    expect(host.textContent).toContain("could not be loaded");
    await submit(); expect(mocks.createMcp).not.toHaveBeenCalled();
    await click("Retry");
    await choose("example-app");
    mocks.createMcp.mockReturnValue(new Promise(() => {}));
    await submit();
    expect(mocks.createMcp).toHaveBeenCalledExactlyOnceWith(42, { name: "synthetic-token", scopes: ["tokamak.usage.read"], expires_in_days: 90, application_id: "example-app" });
  });
  it("preserves deliberate organization-only creation after an empty successful list", async () => {
    mocks.apps.mockResolvedValue({ ...response, applications: [] });
    await openMcp();
    await submit(); expect(mocks.createMcp).not.toHaveBeenCalled();
    await choose("none");
    mocks.createMcp.mockReturnValue(new Promise(() => {}));
    await submit();
    expect(mocks.createMcp).toHaveBeenCalledExactlyOnceWith(42, { name: "synthetic-token", scopes: ["tokamak.usage.read"], expires_in_days: 90 });
  });
  it("discards a late created secret after organization change", async () => {
    const created = deferred<unknown>();
    mocks.createMcp.mockReturnValue(created.promise);
    await openMcp(); await choose("example-app"); await submit();
    await switchOrg();
    await act(async () => root.render(<OrganizationMcpTokens organizationId={43} />));
    await act(async () => created.resolve({ secret: "synthetic-old-secret", token: { name: "old", scopes: [], expires_at: "2030-01-01" } }));
    expect(host.textContent).not.toContain("New MCP token");
    expect(host.innerHTML).not.toContain("synthetic-old-secret");
    expect(mocks.tokens).toHaveBeenCalledTimes(2);
  });
});

describe("application settings scope", () => {
  it("ignores an old organization application list arriving after the current list", async () => {
    const list = deferred<typeof response>(); mocks.apps.mockReturnValueOnce(list.promise);
    await act(async () => root.render(<ApplicationsSettings />));
    await switchOrg();
    await act(async () => list.resolve({ ...response, applications: [{ ...app, name: "Old organization application" }] }));
    expect(host.textContent).not.toContain("Old organization application");
    expect(host.textContent).toContain("Example app");
  });
  it.each(["organization", "account"])("discards late directory secrets after changing %s", async (change) => {
    const created = deferred<unknown>(); mocks.createDirectory.mockReturnValue(created.promise);
    await act(async () => root.render(<ApplicationsSettings />));
    await click("Create directory token"); await submit();
    expect(mocks.createDirectory).toHaveBeenCalledOnce();
    if (change === "organization") await switchOrg();
    else await act(async () => useAuth.setState({ user: { id: "usr_other", name: "Other", email: "other@example.test" } }));
    await act(async () => created.resolve({ secret: "synthetic-old-directory-secret" }));
    expect(host.innerHTML).not.toContain("synthetic-old-directory-secret");
    expect(mocks.apps).toHaveBeenCalledTimes(2);
  });
  it("does not announce or refresh a late consent grant in a different account", async () => {
    const grant = deferred<unknown>(); mocks.grant.mockReturnValue(grant.promise);
    mocks.delegations.mockResolvedValue({ available: [{ organization_id: "org_example", application_id: app.id, application_name: app.name }], delegations: [] });
    await act(async () => root.render(<ApplicationsSettings />));
    await click("Allow"); await submit();
    expect(mocks.grant).toHaveBeenCalledExactlyOnceWith({ organization_id: "org_example", application_id: "example-app", scopes: ["tokamak.usage.read"], expires_in_days: 90 });
    await act(async () => useAuth.setState({ user: { id: "usr_other", name: "Other", email: "other@example.test" } }));
    const reads = mocks.delegations.mock.calls.length;
    await act(async () => grant.resolve({}));
    expect(mocks.success).not.toHaveBeenCalled();
    expect(mocks.delegations).toHaveBeenCalledTimes(reads);
  });
  it.each([true, false])("drops late enablement %s responses without remounting current consent", async (success) => {
    const enabled = deferred<unknown>(); mocks.toggle.mockReturnValue(enabled.promise);
    await act(async () => root.render(<ApplicationsSettings />));
    await act(async () => (host.querySelector('[aria-label="Enable Example app"]') as HTMLInputElement).click());
    expect(mocks.toggle).toHaveBeenCalledOnce();
    await switchOrg();
    const reads = mocks.delegations.mock.calls.length;
    await act(async () => { if (success) enabled.resolve(response); else enabled.reject(new Error("late failure")); });
    expect(mocks.success).not.toHaveBeenCalled(); expect(mocks.error).not.toHaveBeenCalled();
    expect(mocks.delegations).toHaveBeenCalledTimes(reads);
  });
});
