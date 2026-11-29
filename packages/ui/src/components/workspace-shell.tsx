import * as React from "react";

import { cn } from "../lib/utils";
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from "./breadcrumb";
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarInset,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarMenuSub,
  SidebarMenuSubButton,
  SidebarMenuSubItem,
  SidebarProvider,
  SidebarRail,
  SidebarTrigger,
  useSidebar,
} from "./sidebar";

/**
 * `WorkspaceShell` is the one application frame every Tokamak console renders:
 * a collapsible rail on the left (icon mode on desktop, a drawer on mobile,
 * ⌘B / Ctrl+B to toggle), a 52px navbar across the top of the content area
 * carrying breadcrumbs and page-level controls, and a centred content column.
 *
 * It is data-driven and router-agnostic:
 * - `nav` describes the rail as groups of items; the host passes `renderLink`
 *   so items become its router's `<Link>` (with prefetching, active state…)
 *   rather than plain anchors.
 * - `brand`, `header`, `footer` are slots into the rail; `navbarStart`,
 *   `breadcrumbs`, `navbarEnd` are slots into the top bar.
 *
 * The rail collapses to icons; `SidebarMenuButton` shows each item's title as
 * a tooltip in that state, so nothing is lost. Nested items (a section with
 * sub-pages) render as a sub-menu when expanded and fold into their parent
 * when collapsed.
 */
interface WorkspaceNavItem {
  id: string;
  title: string;
  href: string;
  icon?: React.ReactNode;
  /** Rendered as a small trailing badge (count, "new"). */
  badge?: React.ReactNode;
  active?: boolean;
  children?: Omit<WorkspaceNavItem, "children" | "icon">[];
}

interface WorkspaceNavGroup {
  id: string;
  label?: string;
  items: WorkspaceNavItem[];
}

interface WorkspaceBreadcrumb {
  label: React.ReactNode;
  href?: string;
}

type RenderLink = (props: {
  href: string;
  children: React.ReactNode;
  className?: string;
  onClick?: () => void;
}) => React.ReactNode;

interface WorkspaceShellProps {
  children: React.ReactNode;
  nav: WorkspaceNavGroup[];
  renderLink: RenderLink;
  /** Rail header: the brand lockup. Rendered beside the collapse trigger. */
  brand: React.ReactNode;
  /** What the brand collapses to (usually the mark alone). */
  brandCollapsed?: React.ReactNode;
  /** Below the brand, above the nav: an org switcher, a search field… */
  header?: React.ReactNode;
  /** Rail footer: quiet links, then the signed-in person (`WorkspaceAccountMenu`). */
  footer?: React.ReactNode;
  /** Navbar: crumbs for where the user is. Rendered when non-empty. */
  breadcrumbs?: WorkspaceBreadcrumb[];
  /** Navbar: left slot (rare — a back button). */
  navbarStart?: React.ReactNode;
  /** Navbar: right slot — page-level controls and the command palette trigger. */
  navbarEnd?: React.ReactNode;
  /** Content column width. `wide` for dense management tables. */
  contentWidth?: "default" | "wide" | "full";
  /** Default open state on first visit (cookie wins afterwards). */
  defaultOpen?: boolean;
  className?: string;
}

const CONTENT_WIDTH: Record<NonNullable<WorkspaceShellProps["contentWidth"]>, string> = {
  default: "max-w-6xl",
  wide: "max-w-[96rem]",
  full: "max-w-none",
};

function WorkspaceShell({
  children,
  nav,
  renderLink,
  brand,
  brandCollapsed,
  header,
  footer,
  breadcrumbs,
  navbarStart,
  navbarEnd,
  contentWidth = "default",
  defaultOpen = true,
  className,
}: WorkspaceShellProps) {
  const focusHandoff = React.useRef(false);
  return (
    <SidebarProvider defaultOpen={defaultOpen}>
      <WorkspaceRail
        nav={nav}
        renderLink={renderLink}
        brand={brand}
        brandCollapsed={brandCollapsed}
        header={header}
        footer={footer}
        focusHandoff={focusHandoff}
      />
      <SidebarInset className={cn("h-dvh overflow-hidden", className)}>
        <header
          data-slot="workspace-navbar"
          className="flex h-[52px] shrink-0 items-center gap-2 border-b border-border bg-background px-4"
        >
          <WorkspaceSidebarTrigger place="navbar" focusHandoff={focusHandoff} />
          {navbarStart}
          {breadcrumbs && breadcrumbs.length > 0 && (
            <Breadcrumb className="min-w-0">
              <BreadcrumbList className="flex-nowrap">
                {breadcrumbs.map((crumb, i) => {
                  const last = i === breadcrumbs.length - 1;
                  return (
                    <React.Fragment
                      key={`${crumb.href ?? "page"}:${typeof crumb.label === "string" ? crumb.label : "crumb"}`}
                    >
                      <BreadcrumbItem className="min-w-0">
                        {last || !crumb.href ? (
                          <BreadcrumbPage className="truncate">{crumb.label}</BreadcrumbPage>
                        ) : (
                          <BreadcrumbLink asChild className="truncate">
                            {renderLink({ href: crumb.href, children: crumb.label })}
                          </BreadcrumbLink>
                        )}
                      </BreadcrumbItem>
                      {!last && <BreadcrumbSeparator />}
                    </React.Fragment>
                  );
                })}
              </BreadcrumbList>
            </Breadcrumb>
          )}
          <div className="flex-1" />
          {navbarEnd && <div className="flex items-center gap-1.5">{navbarEnd}</div>}
        </header>
        <div data-slot="workspace-content" className="min-h-0 flex-1 overflow-y-auto">
          <div className={cn("mx-auto w-full px-6 py-6 space-y-6", CONTENT_WIDTH[contentWidth])}>
            {children}
          </div>
        </div>
      </SidebarInset>
    </SidebarProvider>
  );
}

/**
 * The rail toggle sits beside the brand while the rail is expanded and in the
 * navbar while it is collapsed (the icon-width rail has no room for it), so
 * collapsing never leaves the desktop without a visible way back. On mobile
 * the navbar one opens the drawer and the rail one, inside it, closes it.
 *
 * Toggling swaps which of the two is shown, so `focusHandoff` carries focus
 * across — a keyboard user can toggle straight back instead of landing on
 * <body>.
 */
function WorkspaceSidebarTrigger({
  place,
  focusHandoff,
}: {
  place: "rail" | "navbar";
  focusHandoff: React.RefObject<boolean>;
}) {
  const { state, isMobile } = useSidebar();
  const ref = React.useRef<HTMLButtonElement>(null);
  const shown = isMobile || (place === "rail") === (state === "expanded");

  React.useEffect(() => {
    if (shown && focusHandoff.current) {
      focusHandoff.current = false;
      ref.current?.focus();
    }
  }, [shown, focusHandoff]);

  return (
    <SidebarTrigger
      ref={ref}
      onClick={(event) => {
        // The mobile drawer manages its own focus (trap, then restore).
        focusHandoff.current = !isMobile && document.activeElement === event.currentTarget;
      }}
      className={cn("shrink-0 text-muted-foreground", place === "navbar" && state === "expanded" && "md:hidden")}
    />
  );
}

function WorkspaceRail({
  nav,
  renderLink,
  brand,
  brandCollapsed,
  header,
  footer,
  focusHandoff,
}: Pick<WorkspaceShellProps, "nav" | "renderLink" | "brand" | "brandCollapsed" | "header" | "footer"> & {
  focusHandoff: React.RefObject<boolean>;
}) {
  const { state, isMobile, setOpenMobile } = useSidebar();
  const collapsed = state === "collapsed" && !isMobile;
  const closeOnMobile = () => {
    if (isMobile) setOpenMobile(false);
  };

  return (
    <Sidebar collapsible="icon" data-slot="workspace-rail">
      <SidebarHeader className="gap-0 p-0">
        <div
          className={cn(
            "flex h-[52px] items-center border-b border-sidebar-border px-3",
            collapsed ? "justify-center" : "gap-2",
          )}
        >
          {collapsed ? (
            (brandCollapsed ?? brand)
          ) : (
            <>
              <div className="min-w-0 flex-1 text-sidebar-foreground">{brand}</div>
              <WorkspaceSidebarTrigger place="rail" focusHandoff={focusHandoff} />
            </>
          )}
        </div>
        {!collapsed && header != null && <div className="px-2 pt-2">{header}</div>}
      </SidebarHeader>

      <SidebarContent>
        {nav.map((group) => (
          <SidebarGroup key={group.id} className="py-1">
            {group.label && <SidebarGroupLabel className="text-eyebrow">{group.label}</SidebarGroupLabel>}
            <SidebarGroupContent>
              <SidebarMenu>
                {group.items.map((item) => {
                  const childActive = item.children?.some((c) => c.active) ?? false;
                  return (
                    <SidebarMenuItem key={item.id}>
                      <SidebarMenuButton asChild isActive={item.active || childActive} tooltip={item.title}>
                        {renderLink({
                          href: item.href,
                          onClick: closeOnMobile,
                          children: (
                            <>
                              {item.icon}
                              <span className="truncate">{item.title}</span>
                              {item.badge != null && (
                                <span className="ml-auto text-xs text-muted-foreground">{item.badge}</span>
                              )}
                            </>
                          ),
                        })}
                      </SidebarMenuButton>
                      {!collapsed && item.children && item.children.length > 0 && (item.active || childActive) && (
                        <SidebarMenuSub>
                          {item.children.map((child) => (
                            <SidebarMenuSubItem key={child.id}>
                              <SidebarMenuSubButton asChild isActive={child.active}>
                                {renderLink({
                                  href: child.href,
                                  onClick: closeOnMobile,
                                  children: <span className="truncate">{child.title}</span>,
                                })}
                              </SidebarMenuSubButton>
                            </SidebarMenuSubItem>
                          ))}
                        </SidebarMenuSub>
                      )}
                    </SidebarMenuItem>
                  );
                })}
              </SidebarMenu>
            </SidebarGroupContent>
          </SidebarGroup>
        ))}
      </SidebarContent>

      {footer != null && <SidebarFooter>{footer}</SidebarFooter>}
      <SidebarRail />
    </Sidebar>
  );
}

export {
  WorkspaceShell,
  type WorkspaceShellProps,
  type WorkspaceNavGroup,
  type WorkspaceNavItem,
  type WorkspaceBreadcrumb,
};
