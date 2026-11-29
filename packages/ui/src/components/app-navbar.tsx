import type * as React from "react";

import { cn } from "../lib/utils";
import { SidebarTrigger } from "./sidebar";

/**
 * `AppNavbar` is the 52px chrome strip that sits at the top of every
 * page's content area, immediately below the app's outer sidebar. Its
 * `border-b` is intentionally pinned to the same y-coordinate as the
 * sidebar header's `border-b` so the two lines meet across the layout.
 *
 * Slot model:
 * - `leading` — left-most node. Defaults to a mobile-only
 *   `<SidebarTrigger>`. Pass an explicit ReactNode (or `null`) to
 *   override. Desktop usually doesn't render anything here because the
 *   sidebar is always-visible.
 * - `section` — short label naming the surface (e.g. "Analytics",
 *   "Team Settings"). Renders as an `<h1 class="text-base font-semibold">`.
 * - `context` — optional chip / breadcrumb / badge rendered next to the
 *   section name (e.g. active team chip).
 * - `actions` — right-aligned slot. Typically a notification bell or
 *   page-specific controls.
 */
interface AppNavbarProps extends Omit<React.ComponentProps<"header">, "title"> {
  /** Short label naming the surface, rendered as an h1. */
  section: React.ReactNode;
  /** Optional chip / breadcrumb beside the section name. */
  context?: React.ReactNode;
  /** Right-aligned slot for notification icons or page-level actions. */
  actions?: React.ReactNode;
  /**
   * Left-most slot. Defaults to a mobile-only `<SidebarTrigger>`. Pass
   * `null` to suppress entirely, or pass a custom ReactNode (e.g. a
   * back button) to override.
   */
  leading?: React.ReactNode;
}

function AppNavbar({
  section,
  context,
  actions,
  leading,
  className,
  ...props
}: AppNavbarProps) {
  const leadingElement =
    leading === undefined ? (
      <SidebarTrigger className="text-muted-foreground md:hidden" />
    ) : (
      leading
    );

  return (
    <header
      data-slot="app-navbar"
      className={cn(
        "flex h-[52px] shrink-0 items-center gap-3 border-b border-border bg-background px-6",
        className,
      )}
      {...props}
    >
      {leadingElement}
      <h1 className="text-base font-semibold text-foreground">{section}</h1>
      {context}
      <div className="flex-1" />
      {actions}
    </header>
  );
}

export { AppNavbar, type AppNavbarProps };
