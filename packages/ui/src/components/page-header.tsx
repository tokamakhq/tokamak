import type * as React from "react";

import { cn } from "../lib/utils";

/**
 * `PageHeader` is the page-level intro block rendered inside a layout's main
 * content area — title, description, and an optional actions slot on the
 * right. Pair with a layout chrome strip (top navbar + tabs) so the
 * `PageHeader` sits *below* navigation, not as a replacement for it. Use one
 * per page (or one per active tab within a page).
 *
 * Composition rules:
 * - `title` renders as an `<h2>` by default. Pass `as="h1"` for layout-level
 *   usage (a column-spanning page title above section content) so the page
 *   keeps a real `<h1>` for assistive tech.
 * - `icon` is a slot — any ReactNode. Consumers typically pass a lucide
 *   icon at `size-6 text-muted-foreground` size.
 * - `actions` sit top-right and align to the title row, not the description.
 */
interface PageHeaderProps extends Omit<React.ComponentProps<"div">, "title"> {
  title: React.ReactNode;
  description?: React.ReactNode;
  icon?: React.ReactNode;
  actions?: React.ReactNode;
  /** Heading level for the title. Default `h2` for section-level use. */
  as?: "h1" | "h2" | "h3";
}

const TITLE_CLASSES_BY_LEVEL: Record<"h1" | "h2" | "h3", string> = {
  h1: "text-base font-semibold",
  h2: "text-2xl font-bold tracking-tight",
  h3: "text-lg font-semibold",
};

function PageHeader({
  title,
  description,
  icon,
  actions,
  as: Heading = "h2",
  className,
  ...props
}: PageHeaderProps) {
  return (
    <div
      data-slot="page-header"
      className={cn(
        "flex flex-wrap items-start justify-between gap-3",
        className,
      )}
      {...props}
    >
      <div className="flex min-w-0 items-start gap-3">
        {icon != null && (
          <div
            aria-hidden="true"
            className="mt-1 shrink-0 text-muted-foreground [&_svg]:size-6"
          >
            {icon}
          </div>
        )}
        <div className="min-w-0">
          <Heading className={TITLE_CLASSES_BY_LEVEL[Heading]}>{title}</Heading>
          {description != null && (
            <p className="mt-1 text-muted-foreground">{description}</p>
          )}
        </div>
      </div>
      {actions != null && <div className="shrink-0">{actions}</div>}
    </div>
  );
}

export { PageHeader, type PageHeaderProps };
