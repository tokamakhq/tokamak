import { describe, expect, it } from "vitest";
import { orgPermissionOf } from "@/stores/platform-rbac-store";
import { ACCOUNT_APPLICATIONS_HREF, ACCOUNT_HREF, AGENTS_HREF, MCP_SETTINGS_HREF, API_KEYS_HREF, BILLING_HREF, CAPTURED_DATA_HREF, GUARDRAILS_HREF, ORGANIZATION_SETTINGS_HREF, ORGANIZATION_SETTINGS_TABS, PEOPLE_HREF, PEOPLE_SETTINGS_HREF, PROVIDERS_HREF, USAGE_REPORTS_HREF, accountSections, breadcrumbsFor, isNavActive, visibleAccountSections, visibleSections, visibleSettingsTabs } from "./nav-model";
const items = (permissions: string[]) => visibleSections({ permissions: new Set(permissions) }).flatMap((s) => s.items);
const group = (permissions: string[], id: string) => visibleSections({ permissions: new Set(permissions) }).find((s) => s.id === id)?.items ?? [];
describe("customer navigation authority", () => {
  it("keeps personal work available while permissions load", () => {
    expect(items([]).map((i) => i.title)).toEqual(["Home", "Analytics", "Agents", "Budgets & limits", "Setup guide", "Documentation"]);
  });
  it("puts Documentation under the Setup guide, as a link out of the app", () => {
    const help = group([], "help");
    expect(help.map((i) => i.title)).toEqual(["Setup guide", "Documentation"]);
    expect(help.find((i) => i.id === "docs")).toMatchObject({ href: "/docs", external: true });
    expect(help.find((i) => i.id === "setup")?.external).toBeUndefined();
  });
  it("orders the rail by ownership: the organization's activity, then its configuration, then help", () => {
    const sections = visibleSections({ permissions: new Set(["org.members.view"]) });
    expect(sections.map((s) => s.label)).toEqual(["Workspace", "Organization", "Help"]);
    expect(group(["org.members.view"], "workspace").map((i) => i.title)).toEqual(["Home", "Analytics", "People", "Agents"]);
    const nav = items(["org.members.view"]);
    expect(nav.some((i) => i.id === "insights")).toBe(false);
    expect(nav.find((i) => i.id === "people")?.href).toBe(PEOPLE_HREF);
    expect(nav.find((i) => i.id === "agents")?.href).toBe(AGENTS_HREF);
  });
  it("shows Insights and Activities only to an organization administrator of an organization that switched it on", () => {
    const perms = new Set(["org.admin", "org.usage_limits.manage"]);
    const on = visibleSections({ permissions: perms, features: { insights: true } }).flatMap((s) => s.items);
    expect(on.map((i) => i.title)).toEqual(["Home", "Analytics", "Insights", "Activities", "Agents", "Budgets & limits", "Settings", "Setup guide", "Documentation"]);
    expect(on.find((i) => i.id === "insights")?.href).toBe("/insights");
    // Activities is the sessions list of the same surface, behind the same gate.
    expect(on.find((i) => i.id === "activities")?.href).toBe("/activities");
    const off = visibleSections({ permissions: perms, features: { insights: false } }).flatMap((s) => s.items);
    expect(off.some((i) => i.id === "insights" || i.id === "activities")).toBe(false);
    const unknown = visibleSections({ permissions: perms }).flatMap((s) => s.items);
    expect(unknown.some((i) => i.id === "insights")).toBe(false);
    const member = visibleSections({ permissions: new Set(["org.members.view"]), features: { insights: true } }).flatMap((s) => s.items);
    expect(member.some((i) => i.id === "insights" || i.id === "activities")).toBe(false);
    // A billing administrator reads spend (org.usage_limits.manage) but not who worked on what.
    const billing = visibleSections({ permissions: new Set(["org.billing.view", "org.billing.manage", "org.usage_limits.manage"]), features: { insights: true } }).flatMap((s) => s.items);
    expect(billing.some((i) => i.id === "insights" || i.id === "activities")).toBe(false);
  });
  it("shows Providers to every member of an organization that switched BYOK on, after Billing & credits", () => {
    const organization = (permissions: string[], features?: Record<string, boolean>) =>
      visibleSections({ permissions: new Set(permissions), features }).find((s) => s.id === "organization")?.items ?? [];
    // A plain member: no management permission, the page degrades to read-only.
    expect(organization([], { byok: true }).find((i) => i.id === "providers")?.href).toBe(PROVIDERS_HREF);
    expect(organization(["org.admin", "org.billing.view"], { byok: true }).map((i) => i.title)).toEqual(["Budgets & limits", "Billing & credits", "Providers", "Settings"]);
    // Off, or not yet known: hidden, so a switched-off feature never flashes into the rail.
    expect(organization(["org.admin"], { byok: false }).some((i) => i.id === "providers")).toBe(false);
    expect(organization(["org.admin"]).some((i) => i.id === "providers")).toBe(false);
    const all = visibleSections({ permissions: new Set(), features: { byok: true } });
    expect(breadcrumbsFor(PROVIDERS_HREF, "Acme", all, { tab: "prices" })).toEqual([
      { label: "Acme", href: "/" }, { label: "Providers", href: PROVIDERS_HREF }, { label: "Models & prices" },
    ]);
    expect(breadcrumbsFor(PROVIDERS_HREF, "Acme", all)).toEqual([{ label: "Acme", href: "/" }, { label: "Providers" }]);
  });
  it("lets a billing administrator reach budgets and credit without people or organization settings", () => {
    const perms = ["org.billing.view", "org.billing.manage", "org.usage_limits.manage"];
    expect(items(perms).some((i) => i.id === "people")).toBe(false);
    const organization = group(perms, "organization");
    expect(organization.map((i) => i.title)).toEqual(["Budgets & limits", "Billing & credits"]);
    expect(organization.find((i) => i.id === "limits")?.href).toBe("/admin/organization/limits");
    expect(organization.find((i) => i.id === "billing")?.href).toBe(BILLING_HREF);
  });
  it("hides Billing & credits on a deployment without billing, and never shows it without the permission", () => {
    const perms = new Set(["org.billing.view", "org.usage_limits.manage"]);
    const billing = (billingEnabled?: boolean) =>
      visibleSections({ permissions: perms, billingEnabled }).flatMap((s) => s.items).some((i) => i.id === "billing");
    // Unknown (omitted) counts as on, so existing deployments are unchanged.
    expect(billing()).toBe(true);
    expect(billing(true)).toBe(true);
    expect(billing(false)).toBe(false);
    // The deployment flag only removes: it never stands in for org.billing.view.
    expect(visibleSections({ permissions: new Set(["org.usage_limits.manage"]), billingEnabled: true }).flatMap((s) => s.items).some((i) => i.id === "billing")).toBe(false);
    // Everything else in the Organization group is unaffected.
    expect(visibleSections({ permissions: perms, billingEnabled: false }).find((s) => s.id === "organization")?.items.map((i) => i.id)).toEqual(["limits"]);
  });
  it("retargets Budgets & limits from the caller's own limits to the organization's for a delegated administrator", () => {
    const delegated = group(["org.usage_limits.manage"], "organization");
    expect(delegated.some((i) => i.id === "billing")).toBe(false);
    expect(delegated.find((i) => i.id === "limits")?.href).toBe("/admin/organization/limits");
    expect(group([], "organization").find((i) => i.id === "limits")?.href).toBe("/settings/usage");
  });
  it("gives members a directory without organization settings", () => {
    expect(items(["org.members.view"]).some((i) => i.id === "people")).toBe(true);
    expect(items(["org.members.view"]).some((i) => i.id === "organization-settings")).toBe(false);
    expect(group(["org.admin"], "organization").find((i) => i.id === "organization-settings")?.href).toBe(ORGANIZATION_SETTINGS_HREF);
  });
  it("keeps the person's own pages out of the rail and ungated", () => {
    const everything = items(["org.admin", "org.billing.view", "org.usage_limits.manage", "org.members.view"]);
    expect(everything.some((i) => i.href.startsWith(ACCOUNT_HREF))).toBe(false);
    expect(accountSections.map((s) => [s.title, s.href])).toEqual([
      ["Profile", ACCOUNT_HREF], ["API keys", API_KEYS_HREF], ["Preferences", "/account/preferences"],
      ["Connected applications", ACCOUNT_APPLICATIONS_HREF], ["Captured data", CAPTURED_DATA_HREF],
    ]);
    expect(accountSections.every((s) => !("permissions" in s))).toBe(true);
  });
  it("gives every member a way to their own application consent", () => {
    // Organization settings (enablement, directory tokens) stay admin-only;
    // the consent is the person's, so it is an ungated Account destination.
    expect(items(["org.members.view"]).some((i) => i.id === "organization-settings")).toBe(false);
    expect(visibleAccountSections(undefined).some((s) => s.href === ACCOUNT_APPLICATIONS_HREF)).toBe(true);
    expect(breadcrumbsFor(ACCOUNT_APPLICATIONS_HREF, "Acme", [])).toEqual([{ label: "Account", href: ACCOUNT_HREF }, { label: "Connected applications" }]);
  });
  it("shows captured data in the Account area only where the organization records", () => {
    expect(visibleAccountSections(undefined).some((s) => s.href === CAPTURED_DATA_HREF)).toBe(false);
    expect(visibleAccountSections({ data_capture: false }).some((s) => s.href === CAPTURED_DATA_HREF)).toBe(false);
    expect(visibleAccountSections({ data_capture: true }).some((s) => s.href === CAPTURED_DATA_HREF)).toBe(true);
    expect(breadcrumbsFor(CAPTURED_DATA_HREF, "Acme", [])).toEqual([{ label: "Account", href: ACCOUNT_HREF }, { label: "Captured data" }]);
  });
  it("does not accept another org or platform standing for an org permission", () => {
    const state = { scopedPermissions: { "platform:": new Set(["org.admin"]), "org:7": new Set(["org.admin"]) } };
    expect(orgPermissionOf(state, "org.admin", 8)).toBe(false);
    expect(orgPermissionOf(state, "org.admin", 7)).toBe(true);
    expect(orgPermissionOf(state, "org.admin", null)).toBe(false);
  });
  it("has one analytics destination and no primary placeholders", () => {
    const nav = items(["org.admin", "org.billing.view", "org.usage_limits.manage", "org.members.view"]);
    expect(nav.filter((i) => i.href === "/analytics")).toHaveLength(1);
    expect(nav.some((i) => /sessions|access-control/.test(i.href))).toBe(false);
    expect(accountSections.some((s) => /sessions/.test(s.href))).toBe(false);
  });
  it("keeps legacy hosts active under their new destination", () => {
    const people = items(["org.members.view"]).find((i) => i.id === "people")!;
    expect(isNavActive("/admin/organization/teams", people.href, undefined, {}, people.aliases)).toBe(true);
    expect(isNavActive("/people/members", people.href)).toBe(true);
    for (const perms of [[], ["org.usage_limits.manage"]]) {
      const limits = items(perms).find((i) => i.id === "limits")!;
      for (const path of ["/settings/usage", "/admin/organization/limits", "/settings/economics", "/settings/runs/r-1"]) {
        expect(isNavActive(path, limits.href, undefined, {}, limits.aliases), `${perms} ${path}`).toBe(true);
      }
      expect(isNavActive(BILLING_HREF, limits.href, undefined, {}, limits.aliases)).toBe(false);
    }
    const settings = items(["org.admin"]).find((i) => i.id === "organization-settings")!;
    expect(isNavActive("/admin/organization/access-control", settings.href, undefined, {}, settings.aliases)).toBe(true);
    expect(isNavActive("/admin/organization/data-capture", settings.href, undefined, {}, settings.aliases)).toBe(true);
    expect(isNavActive(BILLING_HREF, "/")).toBe(false);
    expect(isNavActive("/agents/claude_code", AGENTS_HREF)).toBe(true);
  });
  it("roots organization pages at the organization and account pages at Account", () => {
    const all = visibleSections({ permissions: new Set(["org.billing.view", "org.members.view"]) });
    expect(breadcrumbsFor(BILLING_HREF, "Acme", all)).toEqual([
      { label: "Acme", href: "/" }, { label: "Billing & credits" },
    ]);
    expect(breadcrumbsFor(API_KEYS_HREF, "Acme", all)).toEqual([
      { label: "Account", href: ACCOUNT_HREF }, { label: "API keys" },
    ]);
    expect(breadcrumbsFor("/account/", "Acme", all)).toEqual([
      { label: "Account", href: ACCOUNT_HREF }, { label: "Profile" },
    ]);
    expect(breadcrumbsFor("/account/sessions", "Acme", all)).toEqual([
      { label: "Account", href: ACCOUNT_HREF }, { label: "Sessions" },
    ]);
    expect(breadcrumbsFor("/settings/runs/r-1", "Acme", all)).toEqual([
      { label: "Acme", href: "/" }, { label: "Budgets & limits", href: "/settings/usage" },
      { label: "Workload efficiency", href: "/settings/economics" }, { label: "Run" },
    ]);
    expect(breadcrumbsFor("/people/teams", "Acme", all)).toEqual([
      { label: "Acme", href: "/" }, { label: "People", href: PEOPLE_HREF }, { label: "Teams" },
    ]);
    expect(breadcrumbsFor("/analytics", "Acme", all, { tab: "costs" })).toEqual([
      { label: "Acme", href: "/" }, { label: "Analytics", href: "/analytics" }, { label: "Costs" },
    ]);
    expect(breadcrumbsFor("/", "Acme", all)).toEqual([{ label: "Acme", href: "/" }]);
  });
  it("names the Reports tab under Settings", () => {
    const admin = visibleSections({ permissions: new Set(["org.admin"]), features: {} });
    expect(breadcrumbsFor(USAGE_REPORTS_HREF, "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Settings", href: ORGANIZATION_SETTINGS_HREF }, { label: "Reports" },
    ]);
    expect(ORGANIZATION_SETTINGS_TABS.map((t) => t.id)).toEqual(["general", "people", "mcp", "applications", "data-capture", "reports", "guardrails"]);
  });
  it("shows the People tab right after General, only to the owner and admins", () => {
    // org.admin in the active organization: the owner and admins hold it.
    expect(visibleSettingsTabs({}, { canManagePeople: true }).map((t) => t.id).slice(0, 2)).toEqual(["general", "people"]);
    expect(visibleSettingsTabs({}, { canManagePeople: false }).map((t) => t.id)).not.toContain("people");
    expect(visibleSettingsTabs({}).map((t) => t.id)).not.toContain("people");
    expect(ORGANIZATION_SETTINGS_TABS.find((t) => t.id === "people")?.to).toBe(PEOPLE_SETTINGS_HREF);
    const admin = visibleSections({ permissions: new Set(["org.admin"]), features: {} });
    expect(breadcrumbsFor(PEOPLE_SETTINGS_HREF, "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Settings", href: ORGANIZATION_SETTINGS_HREF }, { label: "People" },
    ]);
  });
  it("shows the Guardrails tab only when the organization's feature resolves on", () => {
    expect(visibleSettingsTabs(undefined).map((t) => t.id)).toEqual(["general", "mcp", "applications", "data-capture", "reports"]);
    expect(visibleSettingsTabs({ guardrails: false }).map((t) => t.id)).toEqual(["general", "mcp", "applications", "data-capture", "reports"]);
    expect(visibleSettingsTabs({ guardrails: true }).map((t) => t.id)).toEqual(["general", "mcp", "applications", "data-capture", "reports", "guardrails"]);
    expect(ORGANIZATION_SETTINGS_TABS.find((t) => t.id === "guardrails")?.to).toBe(GUARDRAILS_HREF);
  });
  it("names the guardrail pages under Settings", () => {
    const admin = visibleSections({ permissions: new Set(["org.admin"]), features: { guardrails: true } });
    const settings = admin.flatMap((s) => s.items).find((i) => i.id === "organization-settings")!;
    expect(isNavActive("/admin/organization/guardrails/grd_1", settings.href, undefined, {}, settings.aliases)).toBe(true);
    expect(breadcrumbsFor(GUARDRAILS_HREF, "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Settings", href: ORGANIZATION_SETTINGS_HREF }, { label: "Guardrails" },
    ]);
    expect(breadcrumbsFor(`${GUARDRAILS_HREF}/grd_1`, "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Settings", href: ORGANIZATION_SETTINGS_HREF }, { label: "Guardrails", href: GUARDRAILS_HREF }, { label: "Policy" },
    ]);
  });
  it("names the data-capture pages under Settings and Insights", () => {
    const admin = visibleSections({ permissions: new Set(["org.admin"]), features: { insights: true, data_capture: true } });
    expect(breadcrumbsFor("/admin/organization/data-capture", "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Settings", href: ORGANIZATION_SETTINGS_HREF }, { label: "Data capture" },
    ]);
    expect(breadcrumbsFor(MCP_SETTINGS_HREF, "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Settings", href: ORGANIZATION_SETTINGS_HREF }, { label: "MCP" },
    ]);
    expect(breadcrumbsFor("/insights/captures", "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Insights", href: "/insights" }, { label: "Captured data" },
    ]);
    expect(breadcrumbsFor("/insights/captures/sessions/5c1e9a2b", "Acme", admin)).toEqual([
      { label: "Acme", href: "/" }, { label: "Insights", href: "/insights" }, { label: "Captured data", href: "/insights/captures" },
      { label: "Sessions", href: "/insights/captures/sessions" }, { label: "Session 5c1e9a…" },
    ]);
    expect(breadcrumbsFor("/insights/captures/exports", "Acme", admin).at(-1)).toEqual({ label: "Exports" });
  });
});
