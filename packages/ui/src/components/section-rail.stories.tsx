import * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";
import { Bell, Key, KeyRound, Settings2, User, BarChart3 } from "lucide-react";

import { SectionRail, SectionRailItem } from "./section-rail";

const meta: Meta<typeof SectionRail> = {
  title: "Components/SectionRail",
  component: SectionRail,
  parameters: {
    layout: "padded",
    docs: {
      description: {
        component:
          "Secondary navigation rail for settings-style two-column layouts. Renders as a vertical list at `lg` breakpoint, a horizontal scrollable strip below it. Use `<SectionRailItem asChild>` with a `<button>` for state-driven section switching or with a `<Link>` for route-driven section switching.",
      },
    },
  },
  tags: ["autodocs"],
};

export default meta;
type Story = StoryObj<typeof SectionRail>;

// Mirrors SettingsDialog's usage: button + local state to drive section
// switching inside a modal or in-page surface.
export const Default: Story = {
  render: () => {
    const sections = [
      { id: "general", label: "General", icon: Settings2 },
      { id: "privacy", label: "Privacy", icon: KeyRound },
      { id: "notifications", label: "Notifications", icon: Bell },
    ];
    const [active, setActive] = React.useState("general");

    return (
      <SectionRail>
        {sections.map((s) => (
          <SectionRailItem
            key={s.id}
            active={active === s.id}
            onClick={() => setActive(s.id)}
          >
            <s.icon />
            <span>{s.label}</span>
          </SectionRailItem>
        ))}
      </SectionRail>
    );
  },
};

// Route-driven section switching: `asChild` with an `<a>` (or framework
// router Link). The primitive's styling applies via composition; the
// underlying element owns its own href / navigation semantics.
export const WithLinks: Story = {
  render: () => {
    const sections = [
      { href: "/dashboard", label: "Profile", icon: User, active: true },
      {
        href: "/dashboard/usage",
        label: "Usage",
        icon: BarChart3,
        active: false,
      },
      {
        href: "/dashboard/api-keys",
        label: "API Keys",
        icon: Key,
        active: false,
      },
    ];

    return (
      <SectionRail>
        {sections.map((s) => (
          <SectionRailItem key={s.href} active={s.active} asChild>
            <a href={s.href}>
              <s.icon />
              <span>{s.label}</span>
            </a>
          </SectionRailItem>
        ))}
      </SectionRail>
    );
  },
};

// Realistic composition — the actual two-column shape consumers will build.
// The SectionRail handles the rail; the outer flex layout is plain Tailwind
// (or compose with `<Cluster align="start">` for the same effect).
export const Realistic: Story = {
  render: () => {
    const sections = [
      { id: "general", label: "General", icon: Settings2 },
      { id: "privacy", label: "Privacy", icon: KeyRound },
      { id: "notifications", label: "Notifications", icon: Bell },
    ];
    const [active, setActive] = React.useState("general");

    return (
      <div className="flex h-[420px] flex-col overflow-hidden rounded-lg border lg:flex-row">
        <div className="border-b lg:w-56 lg:border-b-0 lg:border-r lg:p-4">
          <SectionRail className="p-4 lg:p-0">
            {sections.map((s) => (
              <SectionRailItem
                key={s.id}
                active={active === s.id}
                onClick={() => setActive(s.id)}
              >
                <s.icon />
                <span>{s.label}</span>
              </SectionRailItem>
            ))}
          </SectionRail>
        </div>
        <div className="flex-1 overflow-y-auto p-6">
          <h2 className="mb-2 text-lg font-semibold capitalize">{active}</h2>
          <p className="text-muted-foreground text-sm">
            Selected section content renders here. The active state on the rail
            updates as the consumer flips the {`{active}`} state.
          </p>
        </div>
      </div>
    );
  },
};
