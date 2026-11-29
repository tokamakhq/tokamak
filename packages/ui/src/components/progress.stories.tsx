import type { Meta, StoryObj } from "@storybook/react";
import { useEffect, useState } from "react";
import { Progress } from "./progress";

const meta: Meta<typeof Progress> = {
  title: "Components/Progress",
  component: Progress,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
  argTypes: {
    value: { control: { type: "range", min: 0, max: 100, step: 1 } },
  },
  // aria-progressbar-name: progressbar role requires an accessible name. In
  // real product code, consumers should pass aria-label or wrap with a visible
  // label; the demo provides a generic label so axe doesn't fail the stories.
  args: { value: 60, "aria-label": "Loading progress" },
};
export default meta;
type Story = StoryObj<typeof Progress>;

export const Default: Story = {
  render: (args) => <Progress className="w-72" {...args} />,
};

export const Empty: Story = { args: { value: 0 } };
export const Half: Story = { args: { value: 50 } };
export const Complete: Story = { args: { value: 100 } };

export const Animated: Story = {
  render: () => {
    const [value, setValue] = useState(13);
    useEffect(() => {
      const id = setInterval(
        () => setValue((v) => (v >= 100 ? 0 : v + 7)),
        400,
      );
      return () => clearInterval(id);
    }, []);
    return (
      <Progress aria-label="Loading progress" className="w-72" value={value} />
    );
  },
};
