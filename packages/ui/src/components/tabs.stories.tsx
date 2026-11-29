import type { Meta, StoryObj } from "@storybook/react";
import { expect, userEvent, within } from "storybook/test";
import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "./tabs";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "./card";
import { Button } from "./button";
import { Input } from "./input";
import { Label } from "./label";

const meta: Meta<typeof Tabs> = {
  title: "Components/Tabs",
  component: Tabs,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof Tabs>;

/**
 * Interaction test: clicking a tab activates it and swaps the visible panel.
 * Runs in the Storybook test-runner (axe + play) on every PR.
 */
export const SwitchTabsInteraction: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <Tabs defaultValue="account" className="w-96">
      <TabsList>
        <TabsTrigger value="account">Account</TabsTrigger>
        <TabsTrigger value="password">Password</TabsTrigger>
      </TabsList>
      <TabsContent value="account">Account panel</TabsContent>
      <TabsContent value="password">Password panel</TabsContent>
    </Tabs>
  ),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const account = canvas.getByRole("tab", { name: "Account" });
    const password = canvas.getByRole("tab", { name: "Password" });

    await expect(account).toHaveAttribute("aria-selected", "true");
    await expect(canvas.getByText("Account panel")).toBeVisible();

    await userEvent.click(password);
    await expect(password).toHaveAttribute("aria-selected", "true");
    await expect(canvas.getByText("Password panel")).toBeVisible();
  },
};

export const Default: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <Tabs defaultValue="account" className="w-96">
      <TabsList>
        <TabsTrigger value="account">Account</TabsTrigger>
        <TabsTrigger value="password">Password</TabsTrigger>
      </TabsList>
      <TabsContent value="account">
        <Card>
          <CardHeader>
            <CardTitle>Account</CardTitle>
            <CardDescription>Update your profile name.</CardDescription>
          </CardHeader>
          <CardContent className="space-y-2">
            <Label htmlFor="name">Name</Label>
            <Input id="name" defaultValue="Ashley" />
            <Button size="sm">Save</Button>
          </CardContent>
        </Card>
      </TabsContent>
      <TabsContent value="password">
        <Card>
          <CardHeader>
            <CardTitle>Password</CardTitle>
            <CardDescription>Change your password.</CardDescription>
          </CardHeader>
          <CardContent className="space-y-2">
            <Label htmlFor="pw">New password</Label>
            <Input id="pw" type="password" />
            <Button size="sm">Update</Button>
          </CardContent>
        </Card>
      </TabsContent>
    </Tabs>
  ),
};
