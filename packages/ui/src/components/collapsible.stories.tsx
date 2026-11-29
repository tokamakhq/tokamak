import type { Meta, StoryObj } from "@storybook/react";
import { useState } from "react";
import { ChevronsUpDown } from "lucide-react";
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "./collapsible";
import { Button } from "./button";

const meta: Meta<typeof Collapsible> = {
  title: "Components/Collapsible",
  component: Collapsible,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof Collapsible>;

export const Default: Story = {
  render: () => {
    const [open, setOpen] = useState(false);
    return (
      <Collapsible
        open={open}
        onOpenChange={setOpen}
        className="w-80 space-y-2"
      >
        <div className="flex items-center justify-between gap-3">
          <h4 className="text-sm font-semibold">
            @example-org starred 3 repositories
          </h4>
          <CollapsibleTrigger asChild>
            <Button variant="ghost" size="icon">
              <ChevronsUpDown />
              <span className="sr-only">Toggle</span>
            </Button>
          </CollapsibleTrigger>
        </div>
        <div className="rounded-md border px-3 py-2 font-mono text-xs">
          @acme/cli
        </div>
        <CollapsibleContent className="space-y-2">
          <div className="rounded-md border px-3 py-2 font-mono text-xs">
            @tokamak/ui
          </div>
          <div className="rounded-md border px-3 py-2 font-mono text-xs">
            @acme/protocol
          </div>
        </CollapsibleContent>
      </Collapsible>
    );
  },
};
