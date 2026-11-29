import type * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";

import { Grid } from "./grid";
import { Card, CardContent, CardHeader, CardTitle } from "./card";

const meta: Meta<typeof Grid> = {
  title: "Components/Grid",
  component: Grid,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof Grid>;

const Cell = ({ children }: { children: React.ReactNode }) => (
  <div className="bg-muted text-muted-foreground rounded px-3 py-2 text-sm">
    {children}
  </div>
);

export const Default: Story = {
  render: () => (
    <Grid cols={3}>
      <Cell>One</Cell>
      <Cell>Two</Cell>
      <Cell>Three</Cell>
    </Grid>
  ),
};

export const Cols: Story = {
  render: () => (
    <div className="space-y-6">
      {([1, 2, 3, 4, 6, 12] as const).map((cols) => (
        <div key={cols}>
          <p className="text-eyebrow mb-2">cols={cols}</p>
          <Grid cols={cols}>
            {Array.from({ length: cols }).map((_, i) => (
              // biome-ignore lint/suspicious/noArrayIndexKey: static placeholder cells, never reordered
              <Cell key={i}>{i + 1}</Cell>
            ))}
          </Grid>
        </div>
      ))}
    </div>
  ),
};

export const Gaps: Story = {
  render: () => (
    <div className="space-y-6">
      {(["none", "xs", "sm", "md", "lg", "xl"] as const).map((gap) => (
        <div key={gap}>
          <p className="text-eyebrow mb-2">gap={gap}</p>
          <Grid cols={4} gap={gap}>
            {Array.from({ length: 4 }).map((_, i) => (
              // biome-ignore lint/suspicious/noArrayIndexKey: static placeholder cells, never reordered
              <Cell key={i}>{i + 1}</Cell>
            ))}
          </Grid>
        </div>
      ))}
    </div>
  ),
};

// Realistic dashboard layout: responsive cards via className override
// (Grid's `cols` variant covers the common cases; className extends for
// per-breakpoint responsiveness).
export const Dashboard: Story = {
  render: () => (
    <Grid className="grid-cols-1 md:grid-cols-2 lg:grid-cols-4" gap="md">
      {[
        { label: "Active robots", value: "42" },
        { label: "Pending alerts", value: "7" },
        { label: "Avg uptime", value: "99.4%" },
        { label: "Open issues", value: "12" },
      ].map((stat) => (
        <Card key={stat.label}>
          <CardHeader>
            <CardTitle className="text-eyebrow">{stat.label}</CardTitle>
          </CardHeader>
          <CardContent>
            <p className="text-2xl font-semibold tabular-nums">{stat.value}</p>
          </CardContent>
        </Card>
      ))}
    </Grid>
  ),
};
