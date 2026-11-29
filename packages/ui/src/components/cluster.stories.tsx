import type { Meta, StoryObj } from "@storybook/react";
import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import { Cluster } from "./cluster";
import { Badge } from "./badge";
import { Button } from "./button";

const meta: Meta<typeof Cluster> = {
  title: "Components/Cluster",
  component: Cluster,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof Cluster>;

export const Default: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <Cluster className="max-w-md">
      <Badge>active</Badge>
      <Badge variant="secondary">draft</Badge>
      <Badge variant="outline">archived</Badge>
      <Badge variant="destructive">blocked</Badge>
    </Cluster>
  ),
};

// Action row: wraps cleanly on narrow viewports.
export const ActionRow: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <Cluster
      justify="end"
      gap="sm"
      className="bg-card max-w-md rounded-lg border p-4"
    >
      <Button variant="ghost">Cancel</Button>
      <Button variant="outline">Save draft</Button>
      <Button>Publish</Button>
    </Cluster>
  ),
};

// Tag chips that wrap on overflow — Cluster's main use case.
export const TagList: Story = {
  render: () => (
    <Cluster gap="xs" className="max-w-md">
      {[
        "react",
        "typescript",
        "design-system",
        "tailwind-v4",
        "platform",
        "cockpit",
        "shadcn",
        "storybook",
        "a11y",
        "chromatic",
      ].map((tag) => (
        <Badge key={tag} variant="outline">
          {tag}
        </Badge>
      ))}
    </Cluster>
  ),
};

// Justify variants showing the common positioning options.
export const Justify: Story = {
  render: () => (
    <div className="space-y-3">
      {(["start", "center", "end", "between"] as const).map((justify) => (
        <div key={justify}>
          <p className="text-eyebrow mb-1">justify={justify}</p>
          <Cluster justify={justify} className="bg-card rounded border p-3">
            <Badge variant="outline">left</Badge>
            <Badge variant="outline">middle</Badge>
            <Badge variant="outline">right</Badge>
          </Cluster>
        </div>
      ))}
    </div>
  ),
};
