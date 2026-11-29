import type { Meta, StoryObj } from "@storybook/react";
import { Switch } from "./switch";
import { Label } from "./label";

const meta: Meta<typeof Switch> = {
  title: "Components/Switch",
  component: Switch,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
  argTypes: { disabled: { control: "boolean" } },
  // Bare Switch stories need an accessible name; in real product code consumers
  // wrap in a <Label>, but the standalone demo needs aria-label so axe doesn't
  // fail button-name.
  args: { "aria-label": "Toggle setting" },
};
export default meta;
type Story = StoryObj<typeof Switch>;

export const Default: Story = {};
export const Checked: Story = { args: { defaultChecked: true } };
export const Disabled: Story = { args: { disabled: true } };
export const DisabledChecked: Story = {
  args: { disabled: true, defaultChecked: true },
};

export const WithLabel: Story = {
  render: () => (
    <Label className="flex items-center gap-3">
      <Switch /> Send me product updates
    </Label>
  ),
};
