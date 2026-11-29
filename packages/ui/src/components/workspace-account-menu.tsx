import { ChevronsUpDown, LogOut } from "lucide-react";
import type * as React from "react";

import { Avatar, AvatarFallback, AvatarImage } from "./avatar";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "./dropdown-menu";
import { SidebarMenu, SidebarMenuButton, SidebarMenuItem, useSidebar } from "./sidebar";
import { ThemeMenuRow } from "./theme";

/**
 * `WorkspaceAccountMenu` is the signed-in person's row at the foot of the
 * workspace rail, where Claude, ChatGPT and most workspace apps keep it. Pass
 * it through `WorkspaceShell`'s `footer` slot, after any quiet links.
 *
 * It answers "who am I": avatar, name and email on the row; the host's own
 * account pages, the theme and Log out in the menu. "Which organization am I
 * acting in" belongs to the switcher at the top of the rail, so organization
 * actions do not go here.
 *
 * In the icon rail it shrinks to the avatar (the name becomes a tooltip) and
 * the menu opens to the right; expanded, it opens upward at the row's width.
 * On mobile the row sits in the drawer, and picking a page closes the drawer.
 *
 * Needs a `ThemeProvider` above it.
 */
interface WorkspaceAccountMenuItem {
  id: string;
  label: string;
  icon?: React.ReactNode;
  onSelect: () => void;
}

interface WorkspaceAccountMenuProps {
  name: string;
  email?: string;
  avatarUrl?: string;
  /** Account pages, in order, between the identity and the theme choice. */
  items?: WorkspaceAccountMenuItem[];
  /**
   * The person is on one of their own account pages. The row then reads as the
   * current place, the way an active rail item does.
   */
  active?: boolean;
  onLogout: () => void;
}

// Two letters: first and second word, or the start of a single word. An email
// uses its local part, so "ada.lovelace@…" reads "AL". Exported so a host's
// account page shows the same letters as the row.
function accountInitials(name: string): string {
  const local = name.includes("@") ? name.split("@")[0] : name;
  const parts = local.split(/[\s._-]+/).filter(Boolean);
  if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
  return local.slice(0, 2).toUpperCase() || "?";
}

function WorkspaceAccountMenu({ name, email, avatarUrl, items = [], active = false, onLogout }: WorkspaceAccountMenuProps) {
  const { state, isMobile, setOpenMobile } = useSidebar();
  const collapsed = state === "collapsed" && !isMobile;
  const secondLine = email && email !== name ? email : null;
  const select = (action: () => void) => () => {
    if (isMobile) setOpenMobile(false);
    action();
  };

  return (
    <SidebarMenu>
      <SidebarMenuItem>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <SidebarMenuButton size="lg" isActive={active} tooltip={name} aria-label={`${name}, account menu`}>
              <Avatar className="size-8">
                {avatarUrl ? <AvatarImage src={avatarUrl} alt="" /> : null}
                <AvatarFallback className="text-xs font-semibold" aria-hidden="true">
                  {accountInitials(name)}
                </AvatarFallback>
              </Avatar>
              <span className="grid min-w-0 flex-1 leading-tight">
                <span className="truncate font-medium">{name}</span>
                {secondLine ? <span className="truncate text-xs text-muted-foreground">{secondLine}</span> : null}
              </span>
              <ChevronsUpDown className="ml-auto text-muted-foreground" aria-hidden="true" />
            </SidebarMenuButton>
          </DropdownMenuTrigger>
          <DropdownMenuContent
            side={collapsed ? "right" : "top"}
            align={collapsed ? "end" : "start"}
            sideOffset={collapsed ? 8 : 4}
            className={collapsed ? "min-w-56" : "w-(--radix-dropdown-menu-trigger-width)"}
          >
            <DropdownMenuLabel className="font-normal">
              <span className="block truncate text-sm font-medium">{name}</span>
              {secondLine ? <span className="block truncate text-xs text-muted-foreground">{secondLine}</span> : null}
            </DropdownMenuLabel>
            <DropdownMenuSeparator />
            {items.map((item) => (
              <DropdownMenuItem key={item.id} onSelect={select(item.onSelect)} className="gap-2">
                {item.icon}
                {item.label}
              </DropdownMenuItem>
            ))}
            <ThemeMenuRow />
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={select(onLogout)} className="gap-2">
              <LogOut />
              Log out
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </SidebarMenuItem>
    </SidebarMenu>
  );
}

export { WorkspaceAccountMenu, accountInitials, type WorkspaceAccountMenuItem, type WorkspaceAccountMenuProps };
