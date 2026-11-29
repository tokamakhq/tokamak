import * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";
import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import {
  AlignCenter,
  AlignJustify,
  AlignLeft,
  AlignRight,
  Bold,
  Italic,
  Underline,
  List,
  Columns,
  GanttChart,
  CalendarDays,
} from "lucide-react";
import { ToggleGroup, ToggleGroupItem } from "./toggle-group";

const meta: Meta<typeof ToggleGroup> = {
  title: "Components/ToggleGroup",
  component: ToggleGroup,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof ToggleGroup>;

export const Single: Story = {
  render: () => (
    <ToggleGroup type="single" defaultValue="left" variant="outline">
      <ToggleGroupItem value="left" aria-label="Align left">
        <AlignLeft />
      </ToggleGroupItem>
      <ToggleGroupItem value="center" aria-label="Align center">
        <AlignCenter />
      </ToggleGroupItem>
      <ToggleGroupItem value="right" aria-label="Align right">
        <AlignRight />
      </ToggleGroupItem>
      <ToggleGroupItem value="justify" aria-label="Justify">
        <AlignJustify />
      </ToggleGroupItem>
    </ToggleGroup>
  ),
};

export const Multiple: Story = {
  render: () => (
    <ToggleGroup type="multiple" variant="outline">
      <ToggleGroupItem value="bold" aria-label="Bold">
        <Bold />
      </ToggleGroupItem>
      <ToggleGroupItem value="italic" aria-label="Italic">
        <Italic />
      </ToggleGroupItem>
      <ToggleGroupItem value="underline" aria-label="Underline">
        <Underline />
      </ToggleGroupItem>
    </ToggleGroup>
  ),
};

// Brand-tinted segmented control — the canonical pattern for picking ONE view
// mode from a small bordered set (List / Gantt / Calendar etc.). Soft Blaze
// Orange active state keeps the selection visible without making each chip
// scream like a primary CTA.
export const Segmented: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => {
    const [view, setView] = React.useState("list");
    return (
      <ToggleGroup
        type="single"
        value={view}
        onValueChange={(v) => v && setView(v)}
        variant="segmented"
        size="xs"
      >
        <ToggleGroupItem value="list">
          <List className="size-3" /> List
        </ToggleGroupItem>
        <ToggleGroupItem value="gantt">
          <GanttChart className="size-3" /> Gantt
        </ToggleGroupItem>
        <ToggleGroupItem value="calendar">
          <CalendarDays className="size-3" /> Calendar
        </ToggleGroupItem>
      </ToggleGroup>
    );
  },
};

// Same segmented variant but at `default` size (~h-9) and four options.
// Demonstrates the variant scales from tight filter rows to comfortable
// view-picker rows without changing the class string.
export const SegmentedDefault: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => {
    const [mode, setMode] = React.useState("kanban");
    return (
      <ToggleGroup
        type="single"
        value={mode}
        onValueChange={(v) => v && setMode(v)}
        variant="segmented"
      >
        <ToggleGroupItem value="kanban">
          <Columns className="size-3.5" /> Kanban
        </ToggleGroupItem>
        <ToggleGroupItem value="list">
          <List className="size-3.5" /> List
        </ToggleGroupItem>
        <ToggleGroupItem value="timeline">
          <GanttChart className="size-3.5" /> Timeline
        </ToggleGroupItem>
      </ToggleGroup>
    );
  },
};

// Multi-select filter chips — each priority/tag can be toggled independently.
// Uses type="multiple"; ToggleGroup keeps the array of active values.
export const SegmentedMultiple: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => {
    const [priorities, setPriorities] = React.useState<string[]>([
      "urgent",
      "high",
    ]);
    return (
      <ToggleGroup
        type="multiple"
        value={priorities}
        onValueChange={setPriorities}
        variant="segmented"
        size="xs"
      >
        <ToggleGroupItem value="urgent">Urgent</ToggleGroupItem>
        <ToggleGroupItem value="high">High</ToggleGroupItem>
        <ToggleGroupItem value="medium">Medium</ToggleGroupItem>
        <ToggleGroupItem value="low">Low</ToggleGroupItem>
      </ToggleGroup>
    );
  },
};

export const Sizes: Story = {
  render: () => (
    <div className="flex flex-col items-start gap-2">
      <ToggleGroup type="single" size="sm" variant="outline">
        <ToggleGroupItem value="a">Small A</ToggleGroupItem>
        <ToggleGroupItem value="b">Small B</ToggleGroupItem>
      </ToggleGroup>
      <ToggleGroup type="single" variant="outline">
        <ToggleGroupItem value="a">Default A</ToggleGroupItem>
        <ToggleGroupItem value="b">Default B</ToggleGroupItem>
      </ToggleGroup>
      <ToggleGroup type="single" size="lg" variant="outline">
        <ToggleGroupItem value="a">Large A</ToggleGroupItem>
        <ToggleGroupItem value="b">Large B</ToggleGroupItem>
      </ToggleGroup>
    </div>
  ),
};
