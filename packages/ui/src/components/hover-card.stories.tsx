import type { Meta, StoryObj } from "@storybook/react";
import { HoverCard, HoverCardContent, HoverCardTrigger } from "./hover-card";
import { Avatar, AvatarFallback, AvatarImage } from "./avatar";

const meta: Meta<typeof HoverCard> = {
  title: "Components/HoverCard",
  component: HoverCard,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof HoverCard>;

export const Default: Story = {
  render: () => (
    <HoverCard>
      <HoverCardTrigger className="underline-offset-4 hover:underline" asChild>
        <a href="https://github.com/example-org">@example-org</a>
      </HoverCardTrigger>
      <HoverCardContent className="w-72">
        <div className="flex gap-3">
          <Avatar>
            <AvatarImage src="https://github.com/example-org.png" alt="" />
            <AvatarFallback>MR</AvatarFallback>
          </Avatar>
          <div className="space-y-1">
            <div className="text-sm font-semibold">Example Org</div>
            <p className="text-muted-foreground text-xs">
              Building Tokamak — the orchestration layer for human, agent, and
              robot work.
            </p>
          </div>
        </div>
      </HoverCardContent>
    </HoverCard>
  ),
};
