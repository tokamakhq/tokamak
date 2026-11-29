import type * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";
import { Bell } from "lucide-react";

import { AppNavbar } from "./app-navbar";
import { Button } from "./button";

const meta: Meta<typeof AppNavbar> = {
  title: "Components/AppNavbar",
  component: AppNavbar,
  parameters: { layout: "fullscreen" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof AppNavbar>;

function Chip({ children }: { children: React.ReactNode }) {
  return (
    <div className="inline-flex items-center rounded-md border border-border bg-background px-2.5 py-1 text-xs font-medium text-muted-foreground">
      {children}
    </div>
  );
}

export const Default: Story = {
  render: () => (
    <AppNavbar
      section="Analytics"
      leading={null}
      actions={
        <Button variant="ghost" size="icon" aria-label="Notifications">
          <Bell className="size-4" />
        </Button>
      }
    />
  ),
};

export const WithContextChip: Story = {
  render: () => (
    <AppNavbar
      section="Analytics"
      leading={null}
      context={<Chip>Business · M41</Chip>}
      actions={
        <Button variant="ghost" size="icon" aria-label="Notifications">
          <Bell className="size-4" />
        </Button>
      }
    />
  ),
};

export const SectionOnly: Story = {
  render: () => <AppNavbar section="Team Roadmap" leading={null} />,
};

export const WithCustomLeading: Story = {
  render: () => (
    <AppNavbar
      section="Team Settings"
      leading={
        <Button variant="ghost" size="sm" className="-ml-2">
          ← Back
        </Button>
      }
      context={<Chip>Business</Chip>}
    />
  ),
};
