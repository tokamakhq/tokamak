import type { Meta, StoryObj } from "@storybook/react";
import { Activity, CircleDollarSign, Users } from "lucide-react";

import { Grid } from "./grid";
import { StatCard } from "./stat-card";

const meta: Meta<typeof StatCard> = {
  title: "Components/StatCard",
  component: StatCard,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof StatCard>;

export const Default: Story = {
  render: () => <StatCard label="Spend · 7d" value="$42,883.85" hint="Across 21 active members" />,
};

export const WithIcons: Story = {
  render: () => (
    <Grid cols={3} gap="md">
      <StatCard label="Spend · 7d" value="$42,883.85" icon={<CircleDollarSign />} tone="primary" />
      <StatCard label="Requests · 7d" value="202.9K" icon={<Activity />} tone="info" hint="+12% vs last week" />
      <StatCard label="Active members" value="21" icon={<Users />} tone="success" />
    </Grid>
  ),
};

export const Loading: Story = {
  render: () => (
    <Grid cols={3} gap="md">
      <StatCard label="Spend · 7d" value="" loading />
      <StatCard label="Requests · 7d" value="" loading />
      <StatCard label="Tokens · 7d" value="" loading />
    </Grid>
  ),
};
