import type { Meta, StoryObj } from "@storybook/react";

import { ThemeProvider, ThemeToggle, useTheme } from "./theme";

const meta: Meta<typeof ThemeToggle> = {
  title: "Components/ThemeToggle",
  component: ThemeToggle,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof ThemeToggle>;

function Current() {
  const { theme, resolvedTheme } = useTheme();
  return (
    <p className="text-sm text-muted-foreground">
      Stored: <code>{theme}</code> · applied: <code>{resolvedTheme}</code>
    </p>
  );
}

export const Default: Story = {
  render: () => (
    <ThemeProvider storageKey="storybook-theme">
      <div className="flex items-center gap-4">
        <ThemeToggle />
        <Current />
      </div>
    </ThemeProvider>
  ),
};
