import type * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";

import { Stack } from "./stack";

const meta: Meta<typeof Stack> = {
  title: "Components/Stack",
  component: Stack,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof Stack>;

const Box = ({ children }: { children: React.ReactNode }) => (
  <div className="bg-muted text-muted-foreground rounded px-3 py-2 text-sm">
    {children}
  </div>
);

export const Default: Story = {
  render: () => (
    <Stack className="max-w-md">
      <Box>First</Box>
      <Box>Second</Box>
      <Box>Third</Box>
    </Stack>
  ),
};

export const Gaps: Story = {
  render: () => (
    <div className="grid grid-cols-2 gap-8 md:grid-cols-3 lg:grid-cols-6">
      {(["none", "xs", "sm", "md", "lg", "xl"] as const).map((gap) => (
        <Stack key={gap} gap={gap}>
          <p className="text-eyebrow">gap={gap}</p>
          <Box>A</Box>
          <Box>B</Box>
          <Box>C</Box>
        </Stack>
      ))}
    </div>
  ),
};

export const Alignment: Story = {
  render: () => (
    <div className="grid grid-cols-2 gap-6 md:grid-cols-4">
      {(["start", "center", "end", "stretch"] as const).map((align) => (
        <Stack key={align} align={align} className="bg-card rounded border p-3">
          <p className="text-eyebrow">align={align}</p>
          <Box>Short</Box>
          <Box>A wider element</Box>
        </Stack>
      ))}
    </div>
  ),
};

// Realistic usage — settings page section. Stack with gap="lg" gives the
// canonical vertical rhythm.
export const SettingsSection: Story = {
  render: () => (
    <Stack gap="lg" className="max-w-md">
      <Stack gap="xs">
        <h3 className="text-base font-semibold">Profile</h3>
        <p className="text-muted-foreground text-sm">
          Your account info. Changes apply across all Tokamak products.
        </p>
      </Stack>
      <Stack gap="sm">
        <label htmlFor="display-name" className="text-sm font-medium">
          Display name
        </label>
        <input
          id="display-name"
          type="text"
          defaultValue="Ashley"
          className="border-input bg-background rounded-md border px-3 py-2 text-sm"
        />
      </Stack>
      <Stack gap="sm">
        <label htmlFor="email" className="text-sm font-medium">
          Email
        </label>
        <input
          id="email"
          type="email"
          defaultValue="ashley@corp.test"
          className="border-input bg-background rounded-md border px-3 py-2 text-sm"
        />
      </Stack>
    </Stack>
  ),
};
