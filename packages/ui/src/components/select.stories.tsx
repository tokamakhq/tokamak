import type { Meta, StoryObj } from "@storybook/react";
import { expect, screen, userEvent, waitFor, within } from "storybook/test";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectSeparator,
  SelectTrigger,
  SelectValue,
} from "./select";
import { Label } from "./label";

const meta: Meta<typeof Select> = {
  title: "Components/Select",
  component: Select,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof Select>;

/**
 * Interaction test: opening the trigger reveals the listbox (portalled), and
 * choosing an option updates the trigger's displayed value.
 */
export const SelectOptionInteraction: Story = {
  render: () => (
    <Select>
      <SelectTrigger className="w-56" aria-label="Pick a region">
        <SelectValue placeholder="Pick a region" />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value="us-east-1">US East (N. Virginia)</SelectItem>
        <SelectItem value="us-west-2">US West (Oregon)</SelectItem>
      </SelectContent>
    </Select>
  ),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const trigger = canvas.getByRole("combobox", { name: "Pick a region" });

    await expect(trigger).toHaveTextContent("Pick a region");
    await userEvent.click(trigger);

    const option = await screen.findByRole("option", {
      name: "US West (Oregon)",
    });
    await userEvent.click(option);

    await waitFor(() => expect(trigger).toHaveTextContent("US West (Oregon)"));
  },
};

export const Default: Story = {
  render: () => (
    <Select>
      <SelectTrigger className="w-56" aria-label="Pick a region">
        <SelectValue placeholder="Pick a region" />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value="us-east-1">US East (N. Virginia)</SelectItem>
        <SelectItem value="us-west-2">US West (Oregon)</SelectItem>
        <SelectItem value="eu-west-1">Europe (Ireland)</SelectItem>
        <SelectItem value="ap-southeast-1">Asia Pacific (Singapore)</SelectItem>
      </SelectContent>
    </Select>
  ),
};

export const Grouped: Story = {
  render: () => (
    <div className="grid w-56 gap-2">
      <Label htmlFor="model">Model</Label>
      <Select>
        <SelectTrigger id="model" className="w-56">
          <SelectValue placeholder="Select a model" />
        </SelectTrigger>
        <SelectContent>
          <SelectGroup>
            <SelectLabel>Reasoning</SelectLabel>
            <SelectItem value="opus-4-7">Claude Opus 4.7</SelectItem>
            <SelectItem value="sonnet-4-6">Claude Sonnet 4.6</SelectItem>
          </SelectGroup>
          <SelectSeparator />
          <SelectGroup>
            <SelectLabel>Fast</SelectLabel>
            <SelectItem value="haiku-4-5">Claude Haiku 4.5</SelectItem>
          </SelectGroup>
        </SelectContent>
      </Select>
    </div>
  ),
};

export const Disabled: Story = {
  render: () => (
    <Select disabled>
      <SelectTrigger className="w-56" aria-label="Disabled select">
        <SelectValue placeholder="Disabled" />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value="a">A</SelectItem>
      </SelectContent>
    </Select>
  ),
};
