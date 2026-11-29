import type { Meta, StoryObj } from "@storybook/react";
import { Building2, Gauge, KeyRound, LayoutGrid, Sparkles, UserCircle, Users } from "lucide-react";

import { BrandLogo } from "./brand-logo";
import { CommandPaletteTrigger } from "./command-palette";
import { PageHeader } from "./page-header";
import { StatCard } from "./stat-card";
import { ThemeProvider } from "./theme";
import { WorkspaceAccountMenu } from "./workspace-account-menu";
import { WorkspaceShell } from "./workspace-shell";

const meta: Meta<typeof WorkspaceShell> = {
  title: "Layouts/WorkspaceShell",
  component: WorkspaceShell,
  parameters: { layout: "fullscreen" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof WorkspaceShell>;

const nav = [
  {
    id: "org",
    label: "Organization",
    items: [
      { id: "overview", title: "Overview", href: "#", icon: <LayoutGrid />, active: true },
      { id: "keys", title: "API keys", href: "#", icon: <KeyRound /> },
      { id: "members", title: "Members", href: "#", icon: <Users />, badge: 45 },
      { id: "limits", title: "Limits & budgets", href: "#", icon: <Gauge /> },
    ],
  },
  {
    id: "platform",
    label: "Platform",
    items: [
      { id: "orgs", title: "Organizations", href: "#", icon: <Building2 /> },
      {
        id: "models",
        title: "Models",
        href: "#",
        icon: <Sparkles />,
        children: [
          { id: "providers", title: "Providers", href: "#" },
          { id: "catalogs", title: "Catalogs", href: "#" },
        ],
      },
    ],
  },
];

export const Default: Story = {
  render: () => (
    <ThemeProvider storageKey="storybook-theme">
      <WorkspaceShell
        nav={nav}
        renderLink={({ href, children, className, onClick }) => (
          <a href={href} className={className} onClick={onClick}>
            {children}
          </a>
        )}
        brand={<BrandLogo />}
        brandCollapsed={<BrandLogo wordmark={null} />}
        footer={
          <WorkspaceAccountMenu
            name="Ada Lovelace"
            email="ada@corp.test"
            items={[{ id: "profile", label: "Profile", icon: <UserCircle />, onSelect: () => {} }]}
            onLogout={() => {}}
          />
        }
        breadcrumbs={[{ label: "Acme", href: "#" }, { label: "Overview" }]}
        navbarEnd={<CommandPaletteTrigger onClick={() => {}} />}
      >
        <PageHeader as="h1" title="Acme" description="Your organization's keys, budgets, people and spend." />
        <div className="grid gap-4 sm:grid-cols-3">
          <StatCard label="Spend · 7d" value="$42,883.85" />
          <StatCard label="Requests · 7d" value="202.9K" />
          <StatCard label="Tokens · 7d" value="37.3B" />
        </div>
      </WorkspaceShell>
    </ThemeProvider>
  ),
};
