import { beforeEach, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import type { ReactElement, ReactNode } from "react";
import { ApiError } from "@/lib/api-client";
import { CreateMcpTokenDialog } from "./organization-tokens";

// DOM-free dialog harness: run its real loader and captured form handlers,
// retaining only the dialog's useState values between static renders.
const mocks = vi.hoisted(() => ({
  fetch: vi.fn(), create: vi.fn(), onCreated: vi.fn(), current: true,
  states: [] as unknown[], cursor: 0,
  loaded: { loading: true, error: null as string | null, data: null as unknown },
  load: null as null | (() => Promise<unknown>),
  submit: null as null | ((e: { preventDefault: () => void }) => void),
  name: null as null | ((e: { target: { value: string } }) => void),
  select: null as null | ((value: string) => void),
}));
vi.mock("react", async (original) => ({
  ...await original<typeof import("react")>(),
  useState: (initial: unknown) => {
    const index = mocks.cursor++;
    if (!(index in mocks.states)) mocks.states[index] = typeof initial === "function" ? initial() : initial;
    return [mocks.states[index], (value: unknown) => {
      mocks.states[index] = typeof value === "function" ? value(mocks.states[index]) : value;
    }];
  },
}));
vi.mock("@/lib/api-client", async (original) => ({
  ...await original<typeof import("@/lib/api-client")>(), fetchJsonWithAuth: mocks.fetch,
}));
vi.mock("@/components/people/people-data", () => ({
  useLoaded: (load: () => Promise<unknown>) => { mocks.load = load; return { ...mocks.loaded, reload: vi.fn() }; },
}));
vi.mock("@/components/admin/application-scope", async (original) => ({
  ...await original<typeof import("@/components/admin/application-scope")>(), useApplicationScope: () => () => mocks.current,
}));
vi.mock("@/services/mcp-service", async (original) => ({
  ...await original<typeof import("@/services/mcp-service")>(), mcpService: { createServiceToken: mocks.create },
}));
vi.mock("@tokamak/ui", async (original) => {
  const actual = await original<typeof import("@tokamak/ui")>();
  const childrenOnly = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  return { ...actual,
    Dialog: childrenOnly, DialogHeader: childrenOnly, DialogFooter: childrenOnly,
    DialogTitle: childrenOnly, DialogDescription: childrenOnly,
    DialogContent: ({ children }: { children: ReactNode[] }) => {
      const form = children.find((child) => (child as ReactElement)?.type === "form") as ReactElement<{ onSubmit: typeof mocks.submit }> | undefined;
      mocks.submit = form?.props.onSubmit ?? null;
      return <div>{children}</div>;
    },
    Input: ({ id, onChange, ...props }: { id?: string; onChange: typeof mocks.name }) => {
      if (id === "mcp-token-name") mocks.name = onChange;
      return <input id={id} onChange={onChange ?? undefined} {...props} />;
    },
    Select: ({ value, onValueChange, children }: { value: string; onValueChange: (value: string) => void; children: ReactNode }) => {
      if (value !== "90") mocks.select = onValueChange;
      return <div data-value={value}>{children}</div>;
    },
    SelectTrigger: childrenOnly, SelectContent: childrenOnly, SelectItem: childrenOnly,
    SelectValue: ({ placeholder }: { placeholder?: string }) => <span>{placeholder}</span>,
  };
});
function render() {
  mocks.cursor = 0;
  return renderToStaticMarkup(<CreateMcpTokenDialog organizationId={42} issuable={["tokamak.usage.read"]} onClose={() => {}} onCreated={mocks.onCreated} />);
}
async function load() {
  render();
  try { mocks.loaded.data = await mocks.load!(); mocks.loaded.error = null; }
  catch (error) { mocks.loaded.error = error instanceof Error ? error.message : "Load failed"; }
  mocks.loaded.loading = false;
  return render();
}
async function submit() {
  mocks.submit!({ preventDefault: vi.fn() });
  await Promise.resolve();
}
beforeEach(() => {
  mocks.states = []; mocks.cursor = 0; mocks.current = true;
  mocks.load = null; mocks.submit = null; mocks.name = null; mocks.select = null;
  Object.assign(mocks.loaded, { loading: true, error: null, data: null });
  mocks.fetch.mockReset(); mocks.create.mockReset(); mocks.onCreated.mockReset();
  mocks.create.mockResolvedValue({ secret: "synthetic-secret", endpoint: "https://example.test/v1/mcp", token: { name: "test", scopes: ["tokamak.usage.read"], expires_at: "2030-01-01" } });
});
it("creates an unbound token only after explicit organization-only selection without a registry", async () => {
  mocks.fetch.mockRejectedValue(new ApiError(404, "no applications are registered on this deployment", "applications_unavailable"));
  const html = await load();
  expect(mocks.fetch).toHaveBeenCalledWith("/auth/apps/organization?organization_id=42");
  expect(html).toContain("No application (organization only)");
  expect(html).toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
  mocks.name!({ target: { value: "test" } }); render();
  await submit(); expect(mocks.create).not.toHaveBeenCalled();
  mocks.select!("none");
  expect(render()).not.toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
  await submit();
  expect(mocks.create).toHaveBeenCalledExactlyOnceWith(42, { name: "test", scopes: ["tokamak.usage.read"], expires_in_days: 90 });
  expect(mocks.onCreated).toHaveBeenCalledOnce();
  expect(render()).toContain("New MCP token test");
});
it.each([
  ["generic 404", new ApiError(404, "not found")],
  ["other 404 code", new ApiError(404, "not found", "not_found")],
  ...[401, 403, 500, 503].map((status): [string, ApiError] => [String(status), new ApiError(status, "refused", "applications_unavailable")]),
  ["network", new TypeError("Failed to fetch")],
  ["malformed JSON", new SyntaxError("Unexpected token")],
  ["message only", new Error("applications_unavailable")],
  ["untyped lookalike", { status: 404, code: "applications_unavailable" }],
])("fails closed for %s even with an explicit organization-only choice", async (_, error) => {
  mocks.fetch.mockResolvedValue({ organization_id: 42, applications: [] });
  await load(); mocks.name!({ target: { value: "test" } }); mocks.select!("none"); render();
  mocks.fetch.mockRejectedValue(error);
  const html = await load();
  expect(html).toContain("Connected applications could not be loaded");
  expect(html).not.toContain("No application (organization only)");
  expect(html).toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
  await submit(); expect(mocks.create).not.toHaveBeenCalled();
});
it.each(["different organization", "malformed applications"])("fails closed for a %s response", async (kind) => {
  mocks.fetch.mockResolvedValue(kind === "different organization" ? { organization_id: 43, applications: [] } : { organization_id: 42, applications: {} });
  expect(await load()).toContain("Connected applications could not be loaded");
  await submit(); expect(mocks.create).not.toHaveBeenCalled();
});
it("keeps an explicit enabled application binding on creation", async () => {
  mocks.fetch.mockResolvedValue({ organization_id: 42, applications: [{ id: "example-app", name: "Example app", enabled: true }, { id: "disabled", name: "Disabled app", enabled: false }] });
  const html = await load(); expect(html).not.toContain("Disabled app");
  mocks.name!({ target: { value: "test" } }); mocks.select!("example-app"); render(); await submit();
  expect(mocks.create).toHaveBeenCalledExactlyOnceWith(42, { name: "test", scopes: ["tokamak.usage.read"], expires_in_days: 90, application_id: "example-app" });
});
it("never downgrades a chosen application when a retry reports no registry", async () => {
  mocks.fetch.mockResolvedValue({ organization_id: 42, applications: [{ id: "example-app", name: "Example app", enabled: true }] });
  await load(); mocks.name!({ target: { value: "test" } }); mocks.select!("example-app"); render();
  mocks.fetch.mockRejectedValue(new ApiError(404, "no registry", "applications_unavailable"));
  expect(await load()).toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
  await submit(); expect(mocks.create).not.toHaveBeenCalled();
});
it("does not create in a stale organization after the no-registry response", async () => {
  mocks.fetch.mockRejectedValue(new ApiError(404, "no registry", "applications_unavailable"));
  await load(); mocks.name!({ target: { value: "test" } }); mocks.select!("none"); mocks.current = false; render();
  await submit(); expect(mocks.create).not.toHaveBeenCalled();
});
it("suppresses a late successful creation after the organization changes", async () => {
  mocks.fetch.mockRejectedValue(new ApiError(404, "no registry", "applications_unavailable"));
  await load(); mocks.name!({ target: { value: "test" } }); mocks.select!("none"); render();
  let resolve!: (value: unknown) => void;
  mocks.create.mockReturnValue(new Promise((done) => { resolve = done; }));
  await submit(); mocks.current = false; resolve({ secret: "must-not-display" }); await Promise.resolve();
  expect(mocks.onCreated).not.toHaveBeenCalled(); expect(render()).not.toContain("must-not-display");
});
