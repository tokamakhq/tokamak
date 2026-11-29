"use client";

import * as React from "react";
import * as ToggleGroupPrimitive from "@radix-ui/react-toggle-group";
import type { VariantProps } from "class-variance-authority";

import { cn } from "../lib/utils";
import { toggleVariants } from "./toggle";

const ToggleGroupContext = React.createContext<
  VariantProps<typeof toggleVariants>
>({
  size: "default",
  variant: "default",
});

function ToggleGroup({
  className,
  variant,
  size,
  children,
  ...props
}: React.ComponentProps<typeof ToggleGroupPrimitive.Root> &
  VariantProps<typeof toggleVariants>) {
  return (
    <ToggleGroupPrimitive.Root
      data-slot="toggle-group"
      data-variant={variant}
      data-size={size}
      className={cn(
        "group/toggle-group flex w-fit items-center rounded-md",
        "data-[variant=outline]:shadow-xs",
        // segmented: bordered group container. Internal dividers are added on
        // each ITEM via `border-l` + `first:border-l-0` (see ToggleGroupItem
        // below) — Tailwind's `divide-x` utility didn't compose reliably with
        // the data-variant modifier, so the divider lives on the item.
        "data-[variant=segmented]:border data-[variant=segmented]:border-border data-[variant=segmented]:overflow-hidden",
        className,
      )}
      {...props}
    >
      <ToggleGroupContext.Provider value={{ variant, size }}>
        {children}
      </ToggleGroupContext.Provider>
    </ToggleGroupPrimitive.Root>
  );
}

function ToggleGroupItem({
  className,
  children,
  variant,
  size,
  ...props
}: React.ComponentProps<typeof ToggleGroupPrimitive.Item> &
  VariantProps<typeof toggleVariants>) {
  const context = React.useContext(ToggleGroupContext);

  return (
    <ToggleGroupPrimitive.Item
      data-slot="toggle-group-item"
      data-variant={context.variant || variant}
      data-size={context.size || size}
      className={cn(
        toggleVariants({
          variant: context.variant || variant,
          size: context.size || size,
        }),
        // Items size to their content (drop `flex-1`). With flex-1, all items
        // were forced to the widest item's basis-0 distribution, so longer
        // text labels like "Calendar" overflowed their cell and `justify-center`
        // shoved the icon up against the divider. Content-sized items grow
        // naturally and stay aligned with their padding.
        "shrink-0 rounded-none shadow-none first:rounded-l-md last:rounded-r-md focus:z-10 focus-visible:z-10",
        // outline variant has a border on every item; cancel the doubled-up
        // border between items by removing the left border on non-first.
        "data-[variant=outline]:border-l-0 data-[variant=outline]:first:border-l",
        // segmented variant has no per-item border; we add a 1px left divider
        // to every item EXCEPT the first so neighbors are visually separated
        // without doubling up.
        "data-[variant=segmented]:border-l data-[variant=segmented]:border-border data-[variant=segmented]:first:border-l-0",
        className,
      )}
      {...props}
    >
      {children}
    </ToggleGroupPrimitive.Item>
  );
}

export { ToggleGroup, ToggleGroupItem };
