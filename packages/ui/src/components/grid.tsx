import type * as React from "react";
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../lib/utils";

/**
 * `cols` covers the common grid shapes (1, 2, 3, 4, 6, 12). For arbitrary
 * column counts or per-breakpoint responsiveness (e.g. `grid-cols-1 md:grid-cols-3`),
 * pass the appropriate Tailwind classes via `className` — they merge cleanly
 * with the base `grid` class.
 */
const gridVariants = cva("grid", {
  variants: {
    gap: {
      none: "gap-0",
      xs: "gap-1",
      sm: "gap-2",
      md: "gap-4",
      lg: "gap-6",
      xl: "gap-8",
    },
    cols: {
      1: "grid-cols-1",
      2: "grid-cols-2",
      3: "grid-cols-3",
      4: "grid-cols-4",
      6: "grid-cols-6",
      12: "grid-cols-12",
    },
  },
  defaultVariants: {
    gap: "md",
    cols: 1,
  },
});

interface GridProps
  extends React.ComponentProps<"div">,
    VariantProps<typeof gridVariants> {}

function Grid({ className, gap, cols, ...props }: GridProps) {
  return (
    <div
      data-slot="grid"
      className={cn(gridVariants({ gap, cols }), className)}
      {...props}
    />
  );
}

export { Grid, gridVariants, type GridProps };
