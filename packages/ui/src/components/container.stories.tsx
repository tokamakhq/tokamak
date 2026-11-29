import type { Meta, StoryObj } from "@storybook/react";

import { Container } from "./container";
import { Stack } from "./stack";

const meta: Meta<typeof Container> = {
  title: "Components/Container",
  component: Container,
  parameters: { layout: "fullscreen" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof Container>;

export const Default: Story = {
  render: () => (
    <div className="bg-muted min-h-screen py-8">
      <Container>
        <div className="bg-card rounded border p-6">
          <h2 className="text-base font-semibold">Default container (7xl)</h2>
          <p className="text-muted-foreground mt-1 text-sm">
            Matches the existing <code>max-w-7xl mx-auto px-* lg:px-8</code>{" "}
            convention used across tokamak-web — drop-in replacement for inline
            class soup.
          </p>
        </div>
      </Container>
    </div>
  ),
};

export const Sizes: Story = {
  render: () => (
    <Stack gap="md" className="bg-muted min-h-screen py-8">
      {(["sm", "md", "lg", "xl", "2xl", "7xl"] as const).map((size) => (
        <Container key={size} size={size}>
          <div className="bg-card rounded border p-4 text-sm">
            <span className="text-eyebrow">size={size}</span>
            <p className="mt-1">Container at this size cap.</p>
          </div>
        </Container>
      ))}
    </Stack>
  ),
};

// Realistic page wrapper combining Container + Stack — the canonical pattern
// for a settings or dashboard page header + body.
export const PageWrapper: Story = {
  render: () => (
    <div className="bg-muted min-h-screen py-8">
      <Container>
        <Stack gap="lg">
          <Stack gap="xs">
            <p className="text-eyebrow">Settings</p>
            <h1 className="text-2xl font-semibold">Workspace</h1>
            <p className="text-muted-foreground text-sm">
              Manage members, projects, and integrations for this workspace.
            </p>
          </Stack>
          <div className="bg-card rounded-lg border p-6">
            <p className="text-sm">Members table goes here…</p>
          </div>
          <div className="bg-card rounded-lg border p-6">
            <p className="text-sm">Projects table goes here…</p>
          </div>
        </Stack>
      </Container>
    </div>
  ),
};
