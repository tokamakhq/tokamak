import {
  Activity,
  BookOpen,
  ListChecks,
  BarChart3,
  Bot,
  CreditCard,
  DatabaseZap,
  Gauge,
  KeyRound,
  LayoutGrid,
  Plug,
  Settings,
  SlidersHorizontal,
  Terminal,
  UserCircle,
  Users,
  type LucideIcon,
} from "lucide-react";
import type { WorkspaceBreadcrumb } from "@tokamak/ui";
import { PlatformPermissions } from "@/stores/platform-rbac-store";

// /settings/billing is also the return address handed to the payment
// providers, so it stays where it is.
export const BILLING_HREF = "/settings/billing";
export const ACCOUNT_HREF = "/account";
export const API_KEYS_HREF = "/account/api-keys";
export const CAPTURED_DATA_HREF = "/account/captured-data";
export const ACCOUNT_APPLICATIONS_HREF = "/account/applications";
export const ORGANIZATION_SETTINGS_HREF = "/admin/organization/settings";
export const DATA_CAPTURE_SETTINGS_HREF = "/admin/organization/data-capture";
export const USAGE_REPORTS_HREF = "/admin/organization/reports";
export const MCP_SETTINGS_HREF = "/admin/organization/mcp";
export const APPLICATIONS_HREF = "/admin/organization/applications";
export const CAPTURES_HREF = "/insights/captures";
export const GUARDRAILS_HREF = "/admin/organization/guardrails";
export const PEOPLE_SETTINGS_HREF = "/admin/organization/people";
export interface SettingsTab {
  id: string;
  label: string;
  to: string;
  /** Organization feature that has to resolve ON for the tab to show. */
  feature?: string;
  /**
   * Shown only to the active organization's owner and admins (org.admin in
   * that organization). Core re-checks who may act on whom.
   */
  peopleAdmin?: boolean;
}
/** The Organization settings pages, joined by tabs under the page header. */
export const ORGANIZATION_SETTINGS_TABS: SettingsTab[] = [
  { id: "general", label: "General", to: ORGANIZATION_SETTINGS_HREF },
  { id: "people", label: "People", to: PEOPLE_SETTINGS_HREF, peopleAdmin: true },
  { id: "mcp", label: "MCP", to: MCP_SETTINGS_HREF },
  { id: "applications", label: "Applications", to: APPLICATIONS_HREF },
  { id: "data-capture", label: "Data capture", to: DATA_CAPTURE_SETTINGS_HREF },
  { id: "reports", label: "Reports", to: USAGE_REPORTS_HREF },
  { id: "guardrails", label: "Guardrails", to: GUARDRAILS_HREF, feature: "guardrails" },
];

/**
 * The settings tabs the organization's resolved features allow; an unknown map
 * hides gated tabs. People shows only when the caller is the owner or an admin
 * of the active organization (canManagePeople), and stays hidden while that is
 * unknown.
 */
export function visibleSettingsTabs(
  features: Readonly<Record<string, boolean>> | undefined,
  access: { canManagePeople?: boolean } = {},
): SettingsTab[] {
  return ORGANIZATION_SETTINGS_TABS.filter((t) => featureOn(features, t.feature) && (!t.peopleAdmin || access.canManagePeople === true));
}
export const PEOPLE_HREF = "/people";
export const AGENTS_HREF = "/agents";
export const PROVIDERS_HREF = "/admin/organization/providers";

export interface NavItem {
  id: string;
  title: string;
  href: string;
  icon: LucideIcon;
  search?: Record<string, string>;
  hint?: string;
  keywords?: string[];
  permissions?: string[];
  /** Organization feature that has to resolve ON for the destination to show. */
  feature?: string;
  /** Other paths this destination is considered active for (legacy hosts). */
  aliases?: string[];
  /** Served outside the app (the docs site): opens in a new tab, never routed. */
  external?: boolean;
  /** Needs the deployment's billing service; hidden where it is absent (Tokamak Lite). */
  billing?: boolean;
}
export interface NavSection { id: string; label: string; items: NavItem[] }

// The rail, breadcrumbs and command search share these. Permissions always
// come from the active org's bucket, never the flattened RBAC snapshot.
//
// The rail follows ownership. Workspace is the organization's activity
// (Home → Analytics → People → Agents, from the design package
// todos/new-design-people-agent). Organization is its configuration — budgets,
// credit and its own settings — each a destination of its own. The person's
// own pages are not in the rail at all: they are the Account area
// (accountSections), opened from the account menu at the rail's foot, because
// a key or a theme belongs to the person in every organization they join.
export const navSections: NavSection[] = [{
  id: "workspace", label: "Workspace", items: [
    { id: "home", title: "Home", href: "/", icon: LayoutGrid, hint: "Cost, requests, exceptions and setup" },
    { id: "analytics", title: "Analytics", href: "/analytics", icon: BarChart3, hint: "Overview, costs, reliability and requests", keywords: ["usage", "cost", "spend", "reliability", "requests"] },
    { id: "insights", title: "Insights", href: "/insights", icon: Activity, hint: "Who is coding right now, and when your teams work", keywords: ["live", "sessions", "activity", "heat map", "heatmap", "claude code", "codex", "telemetry"], permissions: [PlatformPermissions.OrgAdmin], feature: "insights" },
    { id: "activities", title: "Activities", href: "/activities", icon: ListChecks, hint: "Every coding session in range, newest first", keywords: ["sessions", "activity", "timeline", "claude code", "codex", "history"], permissions: [PlatformPermissions.OrgAdmin], feature: "insights" },
    { id: "people", title: "People", href: PEOPLE_HREF, icon: Users, hint: "Teams first, then members and invitations", keywords: ["team", "member", "roster", "invite"], permissions: [PlatformPermissions.OrgMembersView], aliases: ["/admin/organization/members", "/admin/organization/teams"] },
    { id: "agents", title: "Agents", href: AGENTS_HREF, icon: Bot, hint: "Agents your organization owns: their keys, owner and usage", keywords: ["claude code", "codex", "opencode", "api key", "attribution", "service account", "bot", "ci"] },
  ],
}, {
  // Budgets & limits points at the caller's own limits and is retargeted to the
  // organization limits page for delegated administrators (visibleSections).
  // Workload efficiency and its run reports are reached from it.
  id: "organization", label: "Organization", items: [
    { id: "limits", title: "Budgets & limits", href: "/settings/usage", icon: Gauge, hint: "Applicable limits and remaining budget", keywords: ["budget", "limit", "quota", "policy"], aliases: ["/settings/usage", "/admin/organization/limits", "/settings/economics", "/settings/runs"] },
    { id: "billing", title: "Billing & credits", href: BILLING_HREF, icon: CreditCard, hint: "Organization credit, payments and receipts", keywords: ["credit", "payment", "receipt", "top up", "card"], permissions: [PlatformPermissions.OrgBillingView], billing: true },
    // Every member of an organization that switched BYOK on may see which
    // models its keys serve; the page itself degrades to that read-only view
    // without org.providers.manage.
    { id: "providers", title: "Providers", href: PROVIDERS_HREF, icon: KeyRound, hint: "Your own provider keys, their models and internal prices", keywords: ["byok", "bring your own key", "anthropic", "openai", "provider key", "internal price"], feature: "byok" },
    { id: "organization-settings", title: "Settings", href: ORGANIZATION_SETTINGS_HREF, icon: Settings, hint: "Enrollment domains, MCP connections, GitHub delivery evidence, data capture, monthly reports and guardrails", keywords: ["organization", "mcp", "applications", "example-app", "directory token", "delegation", "integrations", "oauth", "service token", "domain", "enrollment", "github", "data capture", "recording", "s3", "bucket", "retention", "report", "monthly report", "usage report", "export", "pdf", "csv", "guardrails", "pii", "secrets", "redact", "mask", "cloak", "block"], permissions: [PlatformPermissions.OrgAdmin], aliases: ["/admin/organization/access-control", PEOPLE_SETTINGS_HREF, MCP_SETTINGS_HREF, APPLICATIONS_HREF, DATA_CAPTURE_SETTINGS_HREF, USAGE_REPORTS_HREF, GUARDRAILS_HREF] },
  ],
}, {
  id: "help", label: "Help", items: [
    { id: "setup", title: "Setup guide", href: "/cli", icon: Terminal, hint: "Connect an application or coding tool", keywords: ["install", "sdk", "curl", "cli"] },
    { id: "docs", title: "Documentation", href: "/docs", icon: BookOpen, hint: "Guides and reference, in a new tab", keywords: ["docs", "help", "guide", "reference"], external: true },
  ],
}];

export interface AccountSection {
  id: string;
  title: string;
  href: string;
  icon: LucideIcon;
  hint: string;
  /** Shown only while the active organization has this feature on. */
  feature?: string;
}

// Sections of the Account area. They belong to the signed-in person, so none
// of them is permission-gated. Captured data is the person's own requests in
// the active organization, shown only where that organization records.
export const accountSections: AccountSection[] = [
  { id: "profile", title: "Profile", href: ACCOUNT_HREF, icon: UserCircle, hint: "The account you are signed in with" },
  { id: "api-keys", title: "API keys", href: API_KEYS_HREF, icon: KeyRound, hint: "Your keys in every organization, their payer and their agent" },
  { id: "preferences", title: "Preferences", href: "/account/preferences", icon: SlidersHorizontal, hint: "Theme and detail level on this device" },
  { id: "applications", title: "Connected applications", href: ACCOUNT_APPLICATIONS_HREF, icon: Plug, hint: "Applications such as Example app that may read Tokamak as you, and your consent to them" },
  { id: "captured-data", title: "Captured data", href: CAPTURED_DATA_HREF, icon: DatabaseZap, hint: "What this organization recorded from your requests, and your own exports", feature: "data_capture" },
];

export function visibleAccountSections(features?: Readonly<Record<string, boolean>>): AccountSection[] {
  return accountSections.filter((section) => featureOn(features, section.feature));
}

function allowed(permissions: ReadonlySet<string>, required?: string[]): boolean {
  return !required || required.every((p) => permissions.has(p));
}

// A feature-gated destination shows only once the organization's resolved
// feature map says ON; while the map is unknown it stays hidden, so a switch a
// platform administrator turned off never flashes into the rail.
function featureOn(features: Readonly<Record<string, boolean>> | undefined, feature?: string): boolean {
  return !feature || features?.[feature] === true;
}

// billingEnabled is the deployment's answer (auth-config `billing_enabled`),
// and it only ever removes: the billing destination still needs
// org.billing.view in the active organization. Unknown counts as on.
export function visibleSections({ permissions, features, billingEnabled = true }: { permissions: ReadonlySet<string>; features?: Readonly<Record<string, boolean>>; billingEnabled?: boolean }): NavSection[] {
  return navSections.map((section) => ({
    ...section,
    items: section.items.filter((item) => allowed(permissions, item.permissions) && featureOn(features, item.feature) && (billingEnabled || !item.billing))
      .map((item) => item.id === "limits" && permissions.has(PlatformPermissions.OrgUsageLimits)
        ? { ...item, href: "/admin/organization/limits", hint: "Set budgets and review effective limits" } : item),
  })).filter((section) => section.items.length > 0);
}

function pathMatches(pathname: string, href: string, exact: boolean): boolean {
  if (exact) return pathname === href || pathname === `${href}/`;
  return pathname === href || pathname.startsWith(`${href}/`);
}

export function isNavActive(pathname: string, href: string, search?: Record<string, string>, locationSearch: Record<string, unknown> = {}, aliases: string[] = []): boolean {
  const matches = pathMatches(pathname, href, href === "/") || aliases.some((alias) => pathMatches(pathname, alias, false));
  return matches && (!search || Object.entries(search).every(([k, v]) => String(locationSearch[k] ?? "") === v));
}

// Breadcrumbs: organization › destination › section. People and Analytics
// carry their selected section as the last crumb so a deep link reads
// correctly. The Account area is rooted at Account, not at the organization:
// nothing on it belongs to the organization.
const INSIGHTS_SCOPES: Record<string, string> = { me: "My sessions", team: "Team", org: "Organization" };
const PEOPLE_TABS: Record<string, string> = { teams: "Teams", members: "Members", invitations: "Invitations" };
const PROVIDERS_TABS: Record<string, string> = { keys: "Keys", prices: "Models & prices", activity: "Activity", routing: "Routing" };
const ANALYTICS_TABS: Record<string, string> = { overview: "Overview", costs: "Costs", breakdown: "Breakdown", reliability: "Reliability", requests: "Requests", value: "Value", tools: "Tools", leaderboard: "Leaderboard", efficiency: "Efficiency", policies: "Budgets & policies" };

export function breadcrumbsFor(pathname: string, orgName: string | null | undefined, sections: NavSection[], locationSearch: Record<string, unknown> = {}): WorkspaceBreadcrumb[] {
  if (pathMatches(pathname, ACCOUNT_HREF, false)) {
    const section = accountSections.find((s) => pathMatches(pathname, s.href, s.href === ACCOUNT_HREF));
    const label = section?.title ?? (pathMatches(pathname, "/account/sessions", false) ? "Sessions" : "Profile");
    return [{ label: "Account", href: ACCOUNT_HREF }, { label }];
  }
  const root = { label: orgName ?? "Workspace", href: "/" };
  const item = sections.flatMap((s) => s.items).find((i) => isNavActive(pathname, i.href, i.search, locationSearch, i.aliases));
  if (!item || item.href === "/") return [root];
  const crumbs: WorkspaceBreadcrumb[] = [root, { label: item.title, href: item.href }];
  if (item.id === "limits") {
    if (pathMatches(pathname, "/settings/economics", false)) crumbs.push({ label: "Workload efficiency" });
    else if (pathMatches(pathname, "/settings/runs", false)) crumbs.push({ label: "Workload efficiency", href: "/settings/economics" }, { label: "Run" });
  } else if (item.id === "organization-settings" && pathMatches(pathname, "/admin/organization/access-control", false)) {
    crumbs.push({ label: "Access control" });
  } else if (item.id === "organization-settings" && pathMatches(pathname, PEOPLE_SETTINGS_HREF, false)) {
    crumbs.push({ label: "People" });
  } else if (item.id === "organization-settings" && pathMatches(pathname, MCP_SETTINGS_HREF, false)) {
    crumbs.push({ label: "MCP" });
  } else if (item.id === "organization-settings" && pathMatches(pathname, DATA_CAPTURE_SETTINGS_HREF, false)) {
    crumbs.push({ label: "Data capture" });
  } else if (item.id === "organization-settings" && pathMatches(pathname, USAGE_REPORTS_HREF, false)) {
    crumbs.push({ label: "Reports" });
  } else if (item.id === "organization-settings" && pathMatches(pathname, GUARDRAILS_HREF, false)) {
    const policy = pathname.replace(/\/+$/, "").split("/")[4];
    crumbs.push({ label: "Guardrails", href: GUARDRAILS_HREF });
    if (policy) crumbs.push({ label: policy === "new" ? "New guardrail" : "Policy" });
  } else if (item.id === "people") {
    const parts = pathname.replace(/\/+$/, "").split("/");
    const segment = parts[2] ?? (pathname.startsWith("/admin/organization/teams") ? "teams" : pathname.startsWith("/admin/organization/members") ? "members" : "teams");
    crumbs.push({ label: PEOPLE_TABS[segment] ?? "Teams" });
    if (segment === "teams" && parts[4] === "settings") crumbs.push({ label: "Settings" });
  } else if (item.id === "providers") {
    const tab = typeof locationSearch.tab === "string" ? locationSearch.tab : undefined;
    if (tab && tab !== "keys" && PROVIDERS_TABS[tab]) crumbs.push({ label: PROVIDERS_TABS[tab] });
  } else if (item.id === "analytics") {
    if (pathname.startsWith("/analytics/members/")) crumbs.push({ label: "Member details" });
    else if (locationSearch.view === "credential-source") crumbs.push({ label: "Credential source" });
    else {
      const tab = String(locationSearch.tab ?? "overview");
      crumbs.push({ label: ANALYTICS_TABS[tab] ?? "Overview" });
    }
  } else if (item.id === "insights" && pathMatches(pathname, CAPTURES_HREF, false)) {
    // Captured data and its sessions and exports live under /insights.
    const parts = pathname.replace(/\/+$/, "").split("/");
    crumbs.push({ label: "Captured data", href: CAPTURES_HREF });
    if (parts[3] === "sessions") {
      crumbs.push({ label: "Sessions", href: `${CAPTURES_HREF}/sessions` });
      if (parts[4]) crumbs.push({ label: `Session ${parts[4].slice(0, 6)}…` });
    } else if (parts[3] === "exports") crumbs.push({ label: "Exports" });
  } else if (item.id === "insights") {
    const scope = typeof locationSearch.scope === "string" ? locationSearch.scope : undefined;
    if (scope) crumbs.push({ label: INSIGHTS_SCOPES[scope] ?? "Organization" });
  } else if (item.id === "agents" && pathname.replace(/\/+$/, "").split("/").length > 2) {
    crumbs.push({ label: "Agent" });
  }
  // The final crumb is the current page and carries no link.
  const last = crumbs[crumbs.length - 1];
  crumbs[crumbs.length - 1] = { label: last.label };
  return crumbs;
}
