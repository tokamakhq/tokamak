import type { Meta, StoryObj } from "@storybook/react";
import { Activity, KeyRound, LayoutGrid, Users } from "lucide-react";
import { useState } from "react";

import { CommandPalette, CommandPaletteTrigger } from "./command-palette";

const meta: Meta<typeof CommandPalette> = {
  title: "Components/CommandPalette",
  component: CommandPalette,
  parameters: { layout: "padded" },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof CommandPalette>;

const items = [
  { id: "overview", group: "Organization", title: "Overview", icon: <LayoutGrid />, onSelect: () => {} },
  { id: "keys", group: "Organization", title: "API keys", hint: "Create and revoke", icon: <KeyRound />, onSelect: () => {} },
  { id: "members", group: "Organization", title: "Members", icon: <Users />, onSelect: () => {} },
  { id: "activity", group: "Account", title: "Activity", icon: <Activity />, shortcut: "G A", onSelect: () => {} },
];

function Demo() {
  const [open, setOpen] = useState(false);
  return (
    <>
      <CommandPaletteTrigger onClick={() => setOpen(true)} />
      <CommandPalette items={items} open={open} onOpenChange={setOpen} />
    </>
  );
}

export const Default: Story = {
  render: () => <Demo />,
};
