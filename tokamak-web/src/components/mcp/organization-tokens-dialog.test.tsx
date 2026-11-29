import { beforeEach, describe, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import type { ReactElement, ReactNode } from "react";
import { CreateMcpTokenDialog, McpEndpoint } from "./organization-tokens";
import type { OrganizationMcpToken } from "@/services/mcp-service";

const mocks = vi.hoisted(() => ({
  loaded: { loading: true, error: null as string | null, data: null as { id: string; name: string }[] | null, reload: vi.fn() },
  create: vi.fn(),
  submit: null as null | ((e: { preventDefault: () => void }) => void),
  retry: null as null | (() => void),
}));
vi.mock("@/components/people/people-data", () => ({ useLoaded: () => mocks.loaded }));
vi.mock("@/components/admin/application-scope", () => ({ useApplicationScope: () => () => true }));
vi.mock("@/services/mcp-service", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/services/mcp-service")>(),
  mcpService: { createServiceToken: mocks.create },
}));
vi.mock("@tokamak/ui", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@tokamak/ui")>();
  return { ...actual,
    Dialog: ({ children }: { children: ReactNode }) => children,
    DialogContent: ({ children }: { children: ReactNode[] }) => {
      const form = children.find((child) => (child as ReactElement)?.type === "form") as ReactElement<{ onSubmit: typeof mocks.submit }> | undefined;
      mocks.submit = form?.props.onSubmit ?? null;
      return <div>{children}</div>;
    },
    DialogTitle: ({ children }: { children: ReactNode }) => <h2>{children}</h2>,
    DialogDescription: ({ children }: { children: ReactNode }) => <p>{children}</p>,
  };
});
vi.mock("@tokamak/analytics", async (importOriginal) => ({
  ...await importOriginal<typeof import("@tokamak/analytics")>(),
  ErrorBanner: ({ message, onRetry }: { message: string; onRetry: () => void }) => {
    mocks.retry = onRetry;
    return <div role="alert">{message}<button onClick={onRetry}>Retry</button></div>;
  },
}));
function render() {
  return renderToStaticMarkup(<CreateMcpTokenDialog organizationId={42} issuable={["tokamak.usage.read"]} onClose={() => {}} onCreated={() => {}} />);
}
beforeEach(() => {
  Object.assign(mocks.loaded, { loading: true, error: null, data: null });
  mocks.create.mockReset(); mocks.loaded.reload.mockReset(); mocks.submit = null; mocks.retry = null;
});
describe("MCP token dialog application loading", () => {
  it("shows progress, disables creation and blocks form submission while loading", () => {
    const html = render();
    expect(html).toContain("Loading connected applications");
    expect(html).toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
    mocks.submit!({ preventDefault: vi.fn() });
    expect(mocks.create).not.toHaveBeenCalled();
  });
  it.each(["403 forbidden", "404 not found", "503 unavailable", "network down"])("fails closed with retry for %s", (error) => {
    Object.assign(mocks.loaded, { loading: false, error });
    const html = render();
    expect(html).toContain("Connected applications could not be loaded");
    expect(html).toContain("Retry");
    expect(html).toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
    mocks.submit!({ preventDefault: vi.fn() });
    expect(mocks.create).not.toHaveBeenCalled();
    mocks.retry!();
    expect(mocks.loaded.reload).toHaveBeenCalledOnce();
  });
  it("shows an explicit choice after a successful empty-list retry", () => {
    Object.assign(mocks.loaded, { loading: false, error: null, data: [] });
    const html = render();
    expect(html).toContain("Issued to");
    expect(html).toContain("Choose application or organization only");
    expect(html).not.toContain("could not be loaded");
    expect(html).toMatch(/<button[^>]*type="submit"[^>]*disabled=""/);
    mocks.submit!({ preventDefault: vi.fn() });
    expect(mocks.create).not.toHaveBeenCalled();
  });
});

it("explains public-id and consent requirements for application-bound tokens", () => {
  const token = { application_id: "example-app", scopes: ["tokamak.usage.read"], expires_at: "2030-01-01" } as OrganizationMcpToken;
  const html = renderToStaticMarkup(<McpEndpoint endpoint="https://example.test/v1/mcp" token={token} />);
  expect(html).toContain("X-Tokamak-Act-For");
  expect(html).toContain("usr_…");
  expect(html).toContain("Linking an account is not consent");
  expect(html).toContain("consent scopes");
  expect(html).not.toContain("X-Tokamak-User-Email");
  const orgOnly = renderToStaticMarkup(<McpEndpoint endpoint="https://example.test/v1/mcp" token={{ ...token, application_id: undefined }} />);
  expect(orgOnly).toContain("Where legacy email access is allowed");
});
