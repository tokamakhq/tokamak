import type * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";
import { AlertTriangle, Check, Cpu } from "lucide-react";

import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import { Badge } from "./badge";
import { Button } from "./button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "./card";
import { Kbd, KbdGroup } from "./kbd";
import { Popover, PopoverContent, PopoverTrigger } from "./popover";
import { Separator } from "./separator";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  SheetTrigger,
} from "./sheet";

const meta: Meta = {
  title: "Foundations/Utilities",
  parameters: {
    layout: "padded",
    docs: {
      description: {
        component:
          "@tokamak/ui ships several utility classes (in `tokens.css`) that consumers apply via `className` on any primitive or plain element. These cover surface aesthetics, typography accents, and small animations. They are intentionally NOT baked into individual primitives as variants — the same utility can apply to Card, Sheet, Popover, or a vanilla `<div>` without us duplicating CSS across 8+ components. See each story for the canonical recipe.",
      },
    },
  },
};

export default meta;
type Story = StoryObj;

const TexturedBackdrop = ({ children }: { children: React.ReactNode }) => (
  <div className="bg-muted bg-texture-subtle relative min-h-[18rem] w-full rounded-lg p-6">
    {children}
  </div>
);

// `glass-surface` applied to a Card. The cockpit-panel pattern in isolation.
export const GlassOnCard: Story = {
  render: () => (
    <TexturedBackdrop>
      <Card className="glass-surface w-80 border-0">
        <CardHeader>
          <CardTitle>Event log</CardTitle>
          <CardDescription>2 events · No alerts</CardDescription>
        </CardHeader>
        <CardContent className="text-sm">
          <p>10:00:05 — Mic enabled</p>
          <p>10:00:05 — Telemetry connected</p>
        </CardContent>
      </Card>
    </TexturedBackdrop>
  ),
};

// `glass-surface` on a SheetContent. Note the `!bg-transparent` override —
// Sheet's default `bg-background` would otherwise win against the glass background.
export const GlassOnSheet: Story = {
  render: () => (
    <div className="bg-muted bg-texture-subtle min-h-[20rem] rounded-lg p-6">
      <Sheet>
        <SheetTrigger asChild>
          <Button variant="outline">Open glass sheet</Button>
        </SheetTrigger>
        <SheetContent className="glass-surface !bg-transparent">
          <SheetHeader>
            <SheetTitle>Glass sheet</SheetTitle>
            <SheetDescription>
              Sheet defaults to `bg-background`. The `!bg-transparent` override
              lets the `glass-surface` background show through.
            </SheetDescription>
          </SheetHeader>
        </SheetContent>
      </Sheet>
    </div>
  ),
};

// `glass-surface` on a PopoverContent. Same `!bg-transparent` pattern.
export const GlassOnPopover: Story = {
  render: () => (
    <div className="bg-muted bg-texture-subtle flex min-h-[20rem] items-center justify-center rounded-lg p-6">
      <Popover>
        <PopoverTrigger asChild>
          <Button variant="outline">Open glass popover</Button>
        </PopoverTrigger>
        <PopoverContent className="glass-surface !bg-transparent w-72">
          <div className="space-y-2 text-sm">
            <p className="font-medium">Mode</p>
            <p className="text-muted-foreground">
              Select an operating mode. The popover uses the same glass-surface
              utility — works without modifying Popover itself.
            </p>
          </div>
        </PopoverContent>
      </Popover>
    </div>
  ),
};

// `glass-surface` on a vanilla aside. Proves the utility isn't primitive-bound.
export const GlassOnPlainDiv: Story = {
  render: () => (
    <TexturedBackdrop>
      <aside className="glass-surface w-full max-w-md p-4">
        <p className="text-sm">
          A plain <code>&lt;aside&gt;</code> element with{" "}
          <code>glass-surface</code> applied. No primitive involved — the
          utility composes with any element.
        </p>
      </aside>
    </TexturedBackdrop>
  ),
};

// The cockpit's left-rail stacking pattern: one glass-surface container
// holding two flat inner sections separated by a Separator.
export const StackedPanels: Story = {
  render: () => (
    <TexturedBackdrop>
      <div className="glass-surface w-80 rounded-lg p-3">
        <section>
          <div className="text-eyebrow mb-2 flex items-center justify-between">
            <span>Event log · 2</span>
            <span className="text-success">
              <Check className="inline size-3" /> No alerts
            </span>
          </div>
          <div className="space-y-1 font-mono text-xs">
            <p>10:00:05 — Mic enabled</p>
            <p>10:00:05 — Telemetry connected</p>
          </div>
        </section>
        <Separator className="my-3" />
        <section>
          <div className="text-eyebrow mb-2 flex items-center justify-between">
            <span>Joints · 25</span>
            <Button size="sm" variant="ghost" className="-mr-2 h-6 px-2">
              + Add rule
            </Button>
          </div>
          <div className="space-y-1 font-mono text-xs">
            <p>hip_yaw_l · 0.00 0.12A 58.0°</p>
            <p>hip_roll_l · 0.02 0.08A 56.5°</p>
            <p className="text-destructive">knee_l · 0.90 1.10A 72.5°</p>
          </div>
        </section>
      </div>
    </TexturedBackdrop>
  ),
};

// `text-eyebrow` typography utility across multiple surfaces.
// Use for above-headline small-caps section labels.
export const TextEyebrow: Story = {
  render: () => (
    <div className="space-y-6">
      <div>
        <p className="text-eyebrow mb-1">Account settings</p>
        <h3 className="text-base font-semibold">Profile</h3>
        <p className="text-muted-foreground text-sm">
          Standard "eyebrow" above a heading on a settings page.
        </p>
      </div>

      <Card className="w-72">
        <CardHeader>
          <CardTitle className="text-eyebrow">Robot status</CardTitle>
          <CardDescription>
            Card titles can opt into the eyebrow treatment for dense
            operator-console aesthetics.
          </CardDescription>
        </CardHeader>
      </Card>

      <div className="flex gap-6 text-sm">
        <span className="text-eyebrow">Sidebar group label</span>
        <span className="text-eyebrow">Table section</span>
        <span className="text-eyebrow">Empty state</span>
      </div>
    </div>
  ),
};

// `animated-ring` on a card. Conic-gradient sweep at the border.
export const AnimatedRing: Story = {
  render: () => (
    <div className="flex flex-wrap gap-6">
      <div className="bg-card relative h-24 w-72 rounded-xl p-4">
        <div
          aria-hidden
          className="animated-ring absolute inset-0 rounded-[inherit]"
        />
        <div className="text-sm font-medium">Active session</div>
        <div className="text-muted-foreground text-xs">
          Conic-gradient sweep traces the border.
        </div>
      </div>

      <div className="bg-card relative h-24 w-72 rounded-3xl p-4">
        <div
          aria-hidden
          className="animated-ring absolute inset-0 rounded-[inherit]"
        />
        <div className="text-sm font-medium">Rounded variant</div>
        <div className="text-muted-foreground text-xs">
          Inherits `rounded-*` from its parent.
        </div>
      </div>
    </div>
  ),
};

// `animate-shimmer` on a progress bar.
export const AnimateShimmer: Story = {
  render: () => (
    <div className="space-y-6">
      <div>
        <p className="text-muted-foreground mb-2 text-sm">
          Default Blaze-Orange shimmer
        </p>
        <div className="bg-muted h-2 w-80 overflow-hidden rounded-full">
          <div className="animate-shimmer h-full w-3/4 rounded-full" />
        </div>
      </div>
      <div>
        <p className="text-muted-foreground mb-2 text-sm">
          Custom palette via CSS variable overrides
        </p>
        <div className="bg-muted h-2 w-80 overflow-hidden rounded-full">
          <div
            className="animate-shimmer h-full w-3/4 rounded-full"
            style={
              {
                "--shimmer-from": "oklch(0.58 0.14 145)",
                "--shimmer-via": "oklch(0.78 0.15 145)",
              } as React.CSSProperties
            }
          />
        </div>
      </div>
    </div>
  ),
};

// `animate-cursor-blink` — small but useful for terminal-style UIs.
export const AnimateCursorBlink: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <div className="space-y-3">
      <p className="font-mono text-sm">
        Booting<span className="animate-cursor-blink ml-1">▌</span>
      </p>
      <p className="font-mono text-sm">
        Searching for "robots"
        <span className="animate-cursor-blink bg-primary/60 ml-0.5 inline-block h-[10px] w-[5px] rounded-[1px] align-middle" />
      </p>
    </div>
  ),
};

// Combines glass-surface + text-eyebrow + bg-texture-subtle to reproduce
// the cockpit's EVENT LOG panel for visual parity reference.
export const CockpitPanelReproduction: Story = {
  render: () => (
    <div className="bg-background bg-texture-subtle min-h-[28rem] rounded-lg p-8">
      <div className="glass-surface w-80 rounded-lg p-3">
        <div className="text-eyebrow mb-3 flex items-center justify-between">
          <span>Event log · 2</span>
          <Badge variant="outline" className="gap-1 text-[10px]">
            <Check className="size-3 text-success" /> No alerts
          </Badge>
        </div>
        <div className="grid grid-cols-[auto_1fr_auto] gap-x-2 font-mono text-[11px]">
          <span className="text-destructive">●</span>
          <span>
            <span className="text-muted-foreground">10:00:05</span>{" "}
            <span className="text-destructive">No LiveKit room available</span>
          </span>
          <span className="text-muted-foreground">Radio</span>

          <span className="text-success">●</span>
          <span>
            <span className="text-muted-foreground">10:00:05</span> Mic enabled
          </span>
          <span className="text-muted-foreground">Radio</span>
        </div>

        <Separator className="my-3" />

        <div className="text-eyebrow mb-2 flex items-center gap-2">
          <Cpu className="size-3" />
          <span>System</span>
        </div>
        <p className="text-muted-foreground text-xs">
          Press{" "}
          <KbdGroup>
            <Kbd>⌘</Kbd>
            <Kbd>K</Kbd>
          </KbdGroup>{" "}
          for command palette.
        </p>

        <Separator className="my-3" />

        <div className="flex items-center gap-2 text-xs">
          <AlertTriangle className="size-3 text-warning" />
          <span className="text-warning">
            Replicates the cockpit panel for visual parity. Copy-paste-modify as
            a starting point for the new app.
          </span>
        </div>
      </div>
    </div>
  ),
};
