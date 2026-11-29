import type { Meta, StoryObj } from "@storybook/react";
import { KeyRound, LayoutGrid, SlidersHorizontal, UserCircle } from "lucide-react";

import { BrandLogo } from "./brand-logo";
import { ThemeProvider } from "./theme";
import { WorkspaceAccountMenu } from "./workspace-account-menu";
import { WorkspaceShell } from "./workspace-shell";

const meta: Meta<typeof WorkspaceAccountMenu> = {
  title: "Layouts/WorkspaceAccountMenu",
  component: WorkspaceAccountMenu,
  parameters: { layout: "fullscreen" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof WorkspaceAccountMenu>;

// The menu reads the rail's state, so it only renders inside a shell.
function InShell({ defaultOpen, active = false }: { defaultOpen: boolean; active?: boolean }) {
  return (
    <ThemeProvider storageKey="storybook-theme">
      <WorkspaceShell
        nav={[{ id: "main", items: [{ id: "home", title: "Home", href: "#", icon: <LayoutGrid />, active: !active }] }]}
        renderLink={({ href, children, className, onClick }) => (
          <a href={href} className={className} onClick={onClick}>
            {children}
          </a>
        )}
        brand={<BrandLogo />}
        brandCollapsed={<BrandLogo wordmark={null} />}
        defaultOpen={defaultOpen}
        footer={
          <WorkspaceAccountMenu
            name="Ada Lovelace"
            email="ada@corp.test"
            items={[
              { id: "profile", label: "Profile", icon: <UserCircle />, onSelect: () => {} },
              { id: "api-keys", label: "API keys", icon: <KeyRound />, onSelect: () => {} },
              { id: "preferences", label: "Preferences", icon: <SlidersHorizontal />, onSelect: () => {} },
            ]}
            active={active}
            onLogout={() => {}}
          />
        }
      >
        <p className="text-sm text-muted-foreground">Open the account row at the foot of the rail.</p>
      </WorkspaceShell>
    </ThemeProvider>
  );
}

export const Expanded: Story = { render: () => <InShell defaultOpen /> };

export const Collapsed: Story = { render: () => <InShell defaultOpen={false} /> };

// On one of the person's own pages the row reads as the current place.
export const OnAccountPage: Story = { render: () => <InShell defaultOpen active /> };
