import type { Meta, StoryObj } from "@storybook/react";
import { BarChart3, Settings } from "lucide-react";
import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";

import { PageHeader } from "./page-header";
import { Button } from "./button";

const meta: Meta<typeof PageHeader> = {
  title: "Components/PageHeader",
  component: PageHeader,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof PageHeader>;

export const Default: Story = {
  render: () => (
    <PageHeader
      title="Delivery"
      description="Team usage, spend, and contributor activity."
    />
  ),
};

export const TitleOnly: Story = {
  render: () => <PageHeader title="General" />,
};

export const WithIcon: Story = {
  render: () => (
    <PageHeader
      icon={<Settings />}
      title="Team Settings"
      description="Manage members, projects, and tag-based visibility for this team."
    />
  ),
};

export const WithActions: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <PageHeader
      icon={<BarChart3 />}
      title="Delivery"
      description="Team usage, spend, and contributor activity."
      actions={
        <div className="flex gap-2">
          <Button size="sm" variant="outline">
            Export
          </Button>
          <Button size="sm">Customize</Button>
        </div>
      }
    />
  ),
};

export const AsH1: Story = {
  name: 'as="h1" (layout-level)',
  render: () => (
    <PageHeader
      as="h1"
      title="API Dashboard"
      description="Manage your API keys and monitor usage across the platform."
    />
  ),
};
