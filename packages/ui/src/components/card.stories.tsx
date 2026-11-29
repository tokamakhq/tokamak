import type { Meta, StoryObj } from "@storybook/react";
import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardFooter,
  CardHeader,
  CardTitle,
} from "./card";
import { Button } from "./button";

const meta: Meta<typeof Card> = {
  title: "Components/Card",
  component: Card,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof Card>;

export const Default: Story = {
  render: () => (
    <Card className="w-80">
      <CardHeader>
        <CardTitle>Robot status</CardTitle>
        <CardDescription>Last seen 2 minutes ago</CardDescription>
      </CardHeader>
      <CardContent>
        <p className="text-sm">All systems nominal. Battery at 82%.</p>
      </CardContent>
    </Card>
  ),
};

export const WithFooter: Story = {
  render: () => (
    <Card className="w-80">
      <CardHeader>
        <CardTitle>Confirm action</CardTitle>
        <CardDescription>This will restart the robot.</CardDescription>
      </CardHeader>
      <CardContent>
        <p className="text-sm">It will take about 30 seconds to fully boot.</p>
      </CardContent>
      <CardFooter className="gap-2">
        <Button variant="outline">Cancel</Button>
        <Button variant="destructive">Restart</Button>
      </CardFooter>
    </Card>
  ),
};

export const WithAction: Story = {
  render: () => (
    <Card className="w-80">
      <CardHeader>
        <CardTitle>Team members</CardTitle>
        <CardDescription>12 active across 3 projects</CardDescription>
        <CardAction>
          <Button size="sm" variant="ghost">
            View all
          </Button>
        </CardAction>
      </CardHeader>
    </Card>
  ),
};
