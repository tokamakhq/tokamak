import type { Meta, StoryObj } from "@storybook/react";
import { Input } from "./input";

const meta: Meta<typeof Input> = {
  title: "Components/Input",
  component: Input,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
  argTypes: {
    type: {
      control: "select",
      options: ["text", "email", "password", "number", "search"],
    },
    disabled: { control: "boolean" },
  },
  args: {
    placeholder: "Type something…",
    className: "w-64",
  },
};

export default meta;
type Story = StoryObj<typeof Input>;

export const Default: Story = {};
export const Email: Story = {
  args: { type: "email", placeholder: "you@example.com" },
};
export const Password: Story = {
  args: { type: "password", placeholder: "••••••••" },
};
export const Disabled: Story = {
  args: { disabled: true, value: "Disabled value" },
};
export const Invalid: Story = {
  args: { "aria-invalid": true, placeholder: "Invalid" },
};
