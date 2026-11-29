import type { Meta, StoryObj } from "@storybook/react";
import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import { SectionCard } from "./section-card";
import { Button } from "./button";

const meta: Meta<typeof SectionCard> = {
  title: "Components/SectionCard",
  component: SectionCard,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof SectionCard>;

export const Default: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <SectionCard
      className="w-[28rem]"
      title="API Keys"
      description="Manage tokens used to access the platform."
      actions={<Button size="sm">+ New key</Button>}
    >
      <p className="text-sm text-muted-foreground">
        No keys yet. Create one to start authenticating requests.
      </p>
    </SectionCard>
  ),
};

export const WithoutActions: Story = {
  render: () => (
    <SectionCard
      className="w-[28rem]"
      title="Recent activity"
      description="The last 7 days of changes across your projects."
    >
      <ul className="space-y-2 text-sm">
        <li>ashley pushed 3 commits to ds-pt7</li>
        <li>long opened a PR (uranus frontend stack)</li>
        <li>james merged a PR (analytics revisit)</li>
      </ul>
    </SectionCard>
  ),
};

export const WithoutDescription: Story = {
  render: () => (
    <SectionCard
      className="w-[28rem]"
      title="Team members"
      actions={
        <Button size="sm" variant="ghost">
          Invite
        </Button>
      }
    >
      <p className="text-sm">12 active members across 3 projects.</p>
    </SectionCard>
  ),
};

export const TitleOnly: Story = {
  render: () => (
    <SectionCard className="w-[28rem]" title="Quick stats">
      <dl className="grid grid-cols-3 gap-4 text-sm">
        <div>
          <dt className="text-muted-foreground">Active</dt>
          <dd className="text-2xl font-semibold">42</dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Pending</dt>
          <dd className="text-2xl font-semibold">7</dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Archived</dt>
          <dd className="text-2xl font-semibold">128</dd>
        </div>
      </dl>
    </SectionCard>
  ),
};

export const MultipleActions: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <SectionCard
      className="w-[32rem]"
      title="Environments"
      description="Each environment runs an isolated copy of your services."
      actions={
        <div className="flex gap-2">
          <Button size="sm" variant="outline">
            Import
          </Button>
          <Button size="sm">+ New environment</Button>
        </div>
      }
    >
      <p className="text-sm text-muted-foreground">
        3 environments — production, staging, dev.
      </p>
    </SectionCard>
  ),
};

export const NoHeader: Story = {
  render: () => (
    <SectionCard className="w-[28rem]">
      <p className="text-sm text-muted-foreground">
        Body-only section card — useful when the surrounding layout already
        provides the heading.
      </p>
    </SectionCard>
  ),
};
