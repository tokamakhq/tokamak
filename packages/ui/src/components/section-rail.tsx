import type * as React from "react";
import { Slot } from "@radix-ui/react-slot";
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../lib/utils";

/**
 * `SectionRail` is the secondary-navigation rail used by claude.ai-style
 * settings pages — a vertical list of section links on desktop, a horizontal
 * scrollable strip on narrower viewports. Used inside `<SidebarInset>` or
 * inside a `<Dialog>` to provide section-level navigation for a two-column
 * "rail + content" layout. The outer layout (the actual two columns) is
 * compositional — combine SectionRail with a sibling `<div>` or `Stack`.
 *
 * Pair with `SectionRailItem` (which uses `asChild` so consumers can render
 * a `<button>` for state-driven section switching or a `<Link>` for
 * route-driven section switching).
 */
function SectionRail({ className, ...props }: React.ComponentProps<"nav">) {
  return (
    <nav
      data-slot="section-rail"
      className={cn(
        // Horizontal scrollable strip below `lg`, vertical column at `lg+`.
        "flex flex-row gap-1 overflow-x-auto whitespace-nowrap lg:w-48 lg:flex-col lg:overflow-visible",
        className,
      )}
      {...props}
    />
  );
}

const sectionRailItemVariants = cva(
  "flex shrink-0 cursor-pointer items-center gap-2 rounded-md px-3 py-2 text-sm transition-colors text-left focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 [&_svg]:size-4 [&_svg]:shrink-0",
  {
    variants: {
      active: {
        true: "bg-muted text-foreground",
        false:
          "text-muted-foreground hover:bg-background/50 hover:text-foreground",
      },
    },
    defaultVariants: {
      active: false,
    },
  },
);

interface SectionRailItemProps
  extends Omit<React.ComponentProps<"button">, "type">,
    VariantProps<typeof sectionRailItemVariants> {
  asChild?: boolean;
}

function SectionRailItem({
  className,
  active,
  asChild = false,
  ...props
}: SectionRailItemProps) {
  const Comp = asChild ? Slot : "button";
  return (
    <Comp
      data-slot="section-rail-item"
      data-active={!!active}
      aria-current={active ? "page" : undefined}
      className={cn(sectionRailItemVariants({ active }), className)}
      // `type="button"` only applies when we're rendering a real <button>;
      // for `asChild` consumers (e.g. <a>, <Link>), let the child element
      // own its own semantics.
      {...(asChild ? {} : { type: "button" as const })}
      {...props}
    />
  );
}

export {
  SectionRail,
  SectionRailItem,
  sectionRailItemVariants,
  type SectionRailItemProps,
};
