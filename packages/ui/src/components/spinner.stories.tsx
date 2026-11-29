import type { Meta, StoryObj } from "@storybook/react";

import { Spinner } from "./spinner";
import { Button } from "./button";

const meta: Meta<typeof Spinner> = {
  title: "Components/Spinner",
  component: Spinner,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof Spinner>;

export const Default: Story = {
  render: () => <Spinner />,
};

export const Sized: Story = {
  render: () => (
    <div className="flex items-center gap-6">
      <Spinner className="size-3" />
      <Spinner className="size-4" />
      <Spinner className="size-6" />
      <Spinner className="size-8" />
    </div>
  ),
};

export const Colored: Story = {
  render: () => (
    <div className="flex items-center gap-6">
      <Spinner className="text-muted-foreground" />
      <Spinner className="text-primary" />
      <Spinner className="text-destructive" />
    </div>
  ),
};

export const InsideButton: Story = {
  render: () => (
    <div className="flex flex-col items-start gap-2">
      <Button disabled>
        <Spinner aria-hidden className="-ml-1" />
        Saving…
      </Button>
      <Button variant="outline" disabled>
        <Spinner aria-hidden className="-ml-1" />
        Loading workspaces
      </Button>
    </div>
  ),
};
