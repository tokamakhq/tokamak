import type { Meta, StoryObj } from "@storybook/react";
import { Label } from "./label";
import { RadioGroup, RadioGroupItem } from "./radio-group";

const meta: Meta<typeof RadioGroup> = {
  title: "Components/RadioGroup",
  component: RadioGroup,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof RadioGroup>;

export const Default: Story = {
  render: () => (
    <RadioGroup defaultValue="opus-4-7" className="w-72">
      <div className="flex items-center gap-2">
        <RadioGroupItem value="opus-4-7" id="r1" />
        <Label htmlFor="r1">Claude Opus 4.7</Label>
      </div>
      <div className="flex items-center gap-2">
        <RadioGroupItem value="sonnet-4-6" id="r2" />
        <Label htmlFor="r2">Claude Sonnet 4.6</Label>
      </div>
      <div className="flex items-center gap-2">
        <RadioGroupItem value="haiku-4-5" id="r3" />
        <Label htmlFor="r3">Claude Haiku 4.5</Label>
      </div>
    </RadioGroup>
  ),
};

export const Disabled: Story = {
  render: () => (
    <RadioGroup defaultValue="b" disabled className="w-72">
      <div className="flex items-center gap-2">
        <RadioGroupItem value="a" id="d1" />
        <Label htmlFor="d1">Option A</Label>
      </div>
      <div className="flex items-center gap-2">
        <RadioGroupItem value="b" id="d2" />
        <Label htmlFor="d2">Option B</Label>
      </div>
    </RadioGroup>
  ),
};
