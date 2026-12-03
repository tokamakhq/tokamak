import { useMemo, useState, type ReactNode } from "react";
import { Link, useRouter, useRouterState } from "@tanstack/react-router";
import {
  Activity,
  BarChart3,
  Building2,
  CreditCard,
  Database,
  FileSliders,
  Gauge,
  Inbox,
  KeyRound,
  Landmark,
  Layers,
  Mail,
  Package,
  ReceiptText,
  Settings,
  ShieldAlert,
  ShieldCheck,
  SlidersHorizontal,
  Sparkles,
  Tag,
  Undo2,
  Users,
  Wallet,
  AudioLines,
} from "lucide-react";
import {
  BrandLogo,
  CommandPalette,
  CommandPaletteTrigger,
  WorkspaceAccountMenu,
  WorkspaceShell,
  type CommandPaletteItem,
  type WorkspaceBreadcrumb,
  type WorkspaceNavGroup,
} from "@tokamak/ui";

import { useAuth } from "@/stores/auth-store";
import { useBillingEnabled } from "@/stores/deployment-store";

// The console's whole navigation, in one model the rail, the breadcrumbs and
// the ⌘K palette all read from.
//
// Every entry is platform-scoped: there is no organization area here, because
// platform standing does not reach inside an organization. To act in one, an
// operator uses "Impersonate owner" on the Organizations page, which signs
// them into the customer app as that owner.
interface AdminNavItem {
  id: string;
  label: string;
  to: string;
  icon: typeof Building2;
  hint?: string;
  keywords?: string[];
  children?: { id: string; label: string; to: string; hint?: string }[];
}

interface AdminNavGroup {
  id: string;
  label: string;
  items: AdminNavItem[];
  /** Needs the deployment's billing service; hidden where it is absent (Tokamak Lite). */
  billing?: boolean;
}

export const ADMIN_NAV: AdminNavGroup[] = [
  {
    id: "tenants",
    label: "Tenants",
    items: [
      { id: "organizations", label: "Organizations", to: "/organizations", icon: Building2, hint: "Create, own, archive; Claude Pool", keywords: ["org", "tenant", "pool"] },
      { id: "byok", label: "BYOK", to: "/byok", icon: KeyRound, hint: "Bring your own key: org provider keys, fee, fallback", keywords: ["bring your own key", "provider key", "fee", "fallback"] },
      { id: "people", label: "Directory", to: "/people", icon: Users, hint: "Every account on the platform", keywords: ["users", "members"] },
      { id: "invites", label: "Invites", to: "/invites", icon: Mail, hint: "Access requests", keywords: ["requests", "waitlist"] },
      { id: "access-control", label: "Access control", to: "/access-control", icon: ShieldCheck, hint: "Roles, permissions, scope grants", keywords: ["rbac", "roles"] },
    ],
  },
  {
    id: "catalog",
    label: "Catalog",
    items: [
      {
        id: "models",
        label: "Models",
        to: "/models",
        icon: Sparkles,
        hint: "Models, their offerings, sell prices and costs; go live and retire",
        keywords: ["catalog", "pricing", "price", "offering", "cost", "lifecycle"],
        children: [
          { id: "discovery", label: "Discovery inbox", to: "/models/discovery", hint: "What provider syncs listed: map, create or ignore" },
          { id: "providers", label: "Providers", to: "/models/providers", hint: "Upstream endpoints and keys" },
          { id: "provider-models", label: "Provider models", to: "/models/provider-models", hint: "Per-provider rows: names and aliases (prices are read-only)" },
          { id: "catalogs", label: "Catalogs", to: "/models/catalogs", hint: "Model metadata: architecture and parameters" },
          { id: "pricing", label: "Pricing", to: "/models/pricing", hint: "Current prices; price and activate offerings with no model" },
          { id: "router", label: "Auto router", to: "/models/router", hint: "tokamak/auto: classifier-routed tiers" },
        ],
      },
    ],
  },
  {
    id: "usage",
    label: "Usage",
    items: [
      { id: "usage", label: "Usage analytics", to: "/usage", icon: BarChart3, hint: "Requests, spend, latency and outcomes across every organization", keywords: ["analytics", "spend", "reliability", "usage"] },
      { id: "usage-limits", label: "Usage limits", to: "/usage-limits", icon: Layers, hint: "Platform and per-org caps", keywords: ["budget", "quota"] },
    ],
  },
  {
    id: "billing",
    label: "Billing",
    billing: true,
    items: [
      {
        id: "billing",
        label: "Billing",
        to: "/billing",
        icon: CreditCard,
        hint: "Wallets, deposits, refunds and fee schedules across every organization",
        keywords: ["wallet", "credits", "stripe", "deposit", "refund", "dispute", "fee"],
        children: [
          { id: "billing-wallets", label: "Wallets", to: "/billing/wallets", hint: "Balances, activation state, freezes, auto top-up" },
          { id: "billing-deposits", label: "Deposits", to: "/billing/deposits", hint: "Open purchases: reconcile, close, refund" },
          { id: "billing-payment-events", label: "Payment events", to: "/billing/payment-events", hint: "The payment providers' webhook inbox; replay a stuck event" },
          { id: "billing-refunds", label: "Refunds & disputes", to: "/billing/refunds", hint: "Money going back out, and chargebacks" },
          { id: "billing-fee-schedules", label: "Fee schedules", to: "/billing/fee-schedules", hint: "What a purchase is quoted" },
        ],
      },
    ],
  },
  {
    id: "platform",
    label: "Platform",
    items: [
      { id: "status", label: "Status", to: "/status", icon: Activity, hint: "Every feature: enabled, configured, working", keywords: ["health", "uptime", "deployment", "integrations", "configured", "incident"] },
      { id: "guardrails", label: "Guardrails", to: "/guardrails", icon: ShieldAlert, hint: "Platform enforcement switch and every organization's guardrail counts", keywords: ["pii", "secrets", "redact", "mask", "cloak", "block", "content policy", "dlp"] },
      { id: "feature-flags", label: "Feature flags", to: "/feature-flags", icon: FileSliders, hint: "Global and group flags" },
      { id: "platform-settings", label: "Platform settings", to: "/platform-settings", icon: SlidersHorizontal, hint: "Runtime settings, hot reload", keywords: ["env", "config", "environment", "runtime"] },
      { id: "sign-in-methods", label: "Sign-in methods", to: "/sign-in-methods", icon: KeyRound, hint: "How people sign in: Google, Microsoft, email and password, emailed code", keywords: ["login", "sso", "password", "google", "microsoft", "signup", "register", "magic link"] },
      { id: "audio", label: "Audio", to: "/audio", icon: AudioLines, hint: "Text to speech and Realtime: default model, voice, retries, session limits", keywords: ["tts", "speech", "voice", "realtime", "transcription", "stt", "webrtc"] },
      { id: "traffic-limits", label: "Traffic limits", to: "/traffic-limits", icon: Gauge, hint: "Admission control: concurrency and request rate per scope", keywords: ["rate limit", "throttle", "concurrency", "rpm", "tpm", "admission"] },
      { id: "settings", label: "Settings", to: "/settings", icon: Settings, hint: "Email-domain mappings" },
    ],
  },
];

// Icons for the Models sub-pages, used by the palette only (the rail shows
// children as plain text under their parent).
const CHILD_ICON: Record<string, typeof Building2> = {
  providers: Database,
  "provider-models": Package,
  catalogs: Layers,
  discovery: Inbox,
  pricing: Tag,
  "billing-wallets": Wallet,
  "billing-deposits": Landmark,
  "billing-payment-events": Inbox,
  "billing-refunds": Undo2,
  "billing-fee-schedules": ReceiptText,
};

/**
 * The navigation this deployment can serve. billingEnabled is the server's
 * `billing_enabled` (unknown counts as on); it only ever removes the Billing
 * section, it never grants anything.
 */
export function visibleAdminNav(billingEnabled: boolean): AdminNavGroup[] {
  return ADMIN_NAV.filter((group) => billingEnabled || !group.billing);
}

export function isAdminPathActive(pathname: string, to: string): boolean {
  return pathname === to || pathname.startsWith(`${to}/`);
}

export function adminBreadcrumbs(pathname: string): WorkspaceBreadcrumb[] {
  for (const group of ADMIN_NAV) {
    for (const item of group.items) {
      const child = item.children?.find((c) => isAdminPathActive(pathname, c.to));
      if (child) {
        return [{ label: item.label, href: item.to }, { label: child.label }];
      }
      if (isAdminPathActive(pathname, item.to)) {
        return [{ label: item.label }];
      }
    }
  }
  return [];
}

export function AdminShell({ children }: { children: ReactNode }) {
  const router = useRouter();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const [paletteOpen, setPaletteOpen] = useState(false);
  const billingEnabled = useBillingEnabled();
  const groups = useMemo(() => visibleAdminNav(billingEnabled), [billingEnabled]);

  const nav: WorkspaceNavGroup[] = useMemo(
    () =>
      groups.map((group) => ({
        id: group.id,
        label: group.label,
        items: group.items.map((item) => {
          const Icon = item.icon;
          const childActive = item.children?.some((c) => isAdminPathActive(pathname, c.to)) ?? false;
          return {
            id: item.id,
            title: item.label,
            href: item.to,
            icon: <Icon />,
            // A parent with children is "active" for its own index page only;
            // the child rows carry their own active state.
            active: pathname === item.to || (!item.children && isAdminPathActive(pathname, item.to)) || childActive,
            children: item.children?.map((c) => ({
              id: c.id,
              title: c.label,
              href: c.to,
              active: isAdminPathActive(pathname, c.to),
            })),
          };
        }),
      })),
    [groups, pathname],
  );

  const paletteItems: CommandPaletteItem[] = useMemo(
    () => [
      ...groups.flatMap((group) =>
        group.items.flatMap((item) => {
          const Icon = item.icon;
          const own: CommandPaletteItem = {
            id: item.id,
            group: group.label,
            title: item.label,
            hint: item.hint,
            icon: <Icon />,
            keywords: item.keywords,
            onSelect: () => void router.navigate({ to: item.to }),
          };
          const kids: CommandPaletteItem[] = (item.children ?? []).map((c) => {
            const ChildIcon = CHILD_ICON[c.id] ?? Icon;
            return {
              id: c.id,
              group: group.label,
              title: `${item.label} · ${c.label}`,
              hint: c.hint,
              icon: <ChildIcon />,
              onSelect: () => void router.navigate({ to: c.to }),
            };
          });
          return [own, ...kids];
        }),
      ),
    ],
    [groups, router],
  );

  const breadcrumbs = useMemo(() => adminBreadcrumbs(pathname), [pathname]);

  return (
    <>
      <WorkspaceShell
        nav={nav}
        contentWidth="wide"
        renderLink={({ href, children: linkChildren, className, onClick }) => (
          <Link to={href} className={className} onClick={onClick}>
            {linkChildren}
          </Link>
        )}
        brand={<BrandLogo product="Admin" />}
        brandCollapsed={<BrandLogo wordmark={null} />}
        footer={<OperatorMenu />}
        breadcrumbs={breadcrumbs}
        navbarEnd={<CommandPaletteTrigger onClick={() => setPaletteOpen(true)} />}
      >
        {children}
      </WorkspaceShell>
      <CommandPalette items={paletteItems} open={paletteOpen} onOpenChange={setPaletteOpen} />
    </>
  );
}

// The operator at the foot of the rail: who is signed in, the theme, the exit.
function OperatorMenu() {
  const user = useAuth((s) => s.user);
  const logout = useAuth((s) => s.logout);

  return (
    <WorkspaceAccountMenu
      name={user?.name || user?.email || "Operator"}
      email={user?.email}
      avatarUrl={user?.avatar}
      onLogout={() => void logout()}
    />
  );
}
