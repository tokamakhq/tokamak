import type { Meta, StoryObj } from "@storybook/react";
import { Separator } from "./separator";

const meta: Meta<typeof Separator> = {
  title: "Components/Separator",
  component: Separator,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof Separator>;

export const Horizontal: Story = {
  render: () => (
    <div className="w-72">
      <div className="text-sm font-medium">Tokamak</div>
      <p className="text-muted-foreground text-xs">Design system primitives.</p>
      <Separator className="my-4" />
      <div className="text-muted-foreground flex h-5 items-center gap-3 text-xs">
        <span>Docs</span>
        <Separator orientation="vertical" />
        <span>API</span>
        <Separator orientation="vertical" />
        <span>Source</span>
      </div>
    </div>
  ),
};

export const Vertical: Story = {
  render: () => (
    <div className="text-muted-foreground flex h-6 items-center gap-3 text-sm">
      <span>Blog</span>
      <Separator orientation="vertical" />
      <span>Docs</span>
      <Separator orientation="vertical" />
      <span>Source</span>
    </div>
  ),
};
