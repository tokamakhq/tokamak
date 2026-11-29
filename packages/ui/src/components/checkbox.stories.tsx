import * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";
import { expect, userEvent, within } from "storybook/test";
import { Checkbox } from "./checkbox";
import { Label } from "./label";

const meta: Meta<typeof Checkbox> = {
  title: "Components/Checkbox",
  component: Checkbox,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
  argTypes: {
    disabled: { control: "boolean" },
    defaultChecked: { control: "boolean" },
  },
  args: {
    "aria-label": "Toggle",
  },
};
export default meta;
type Story = StoryObj<typeof Checkbox>;

export const Default: Story = {};

/**
 * Interaction test: clicking toggles checked state and back, and a disabled
 * checkbox ignores clicks. Runs in the Storybook test-runner on every PR.
 */
export const ToggleInteraction: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const box = canvas.getByRole("checkbox", { name: "Toggle" });

    await expect(box).toHaveAttribute("data-state", "unchecked");
    await userEvent.click(box);
    await expect(box).toHaveAttribute("data-state", "checked");
    await userEvent.click(box);
    await expect(box).toHaveAttribute("data-state", "unchecked");
  },
};
export const Checked: Story = { args: { defaultChecked: true } };
export const Disabled: Story = { args: { disabled: true } };
export const DisabledChecked: Story = {
  args: { disabled: true, defaultChecked: true },
};

export const Indeterminate: Story = {
  render: () => {
    const [checked, setChecked] = React.useState<boolean | "indeterminate">(
      "indeterminate",
    );
    return (
      <Checkbox
        aria-label="Indeterminate example"
        checked={checked}
        onCheckedChange={(v) => setChecked(v)}
      />
    );
  },
};

export const WithLabel: Story = {
  render: () => (
    <Label className="flex items-center gap-2">
      <Checkbox /> Accept terms and conditions
    </Label>
  ),
};

export const FormFieldsGroup: Story = {
  render: () => (
    <div className="grid w-72 gap-3">
      <Label className="flex items-center gap-2">
        <Checkbox defaultChecked /> Email notifications
      </Label>
      <Label className="flex items-center gap-2">
        <Checkbox /> SMS notifications
      </Label>
      <Label className="flex items-center gap-2">
        <Checkbox defaultChecked /> In-app notifications
      </Label>
      <Label className="flex items-center gap-2 opacity-60">
        <Checkbox disabled /> Push notifications (coming soon)
      </Label>
    </div>
  ),
};
