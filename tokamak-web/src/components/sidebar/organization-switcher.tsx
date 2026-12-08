import { useRouter } from "@tanstack/react-router";
import { Check, ChevronsUpDown, Plus, Settings } from "lucide-react";
import { toast } from "@tokamak/ui";
import { DropDrawer, DropDrawerContent, DropDrawerItem, DropDrawerLabel, DropDrawerSeparator, DropDrawerTrigger } from "@interfaces/ui/dropdrawer";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission } from "@/stores/platform-rbac-store";

export function OrganizationSwitcher() {
  const router = useRouter();
  const { organizations, workspaceOnly, activeOrganizationId, isSwitching, switchOrganization } = useOrganizationStore();
  const active = resolveActiveOrganization(organizations, activeOrganizationId);
  const canManage = useOrgPermission(PlatformPermissions.OrgAdmin, active?.id);
  return <DropDrawer>
    <DropDrawerTrigger asChild>
      <button type="button" disabled={isSwitching} data-testid="org-switcher-trigger"
        aria-label={`Current organization: ${active?.name ?? "none"}`}
        className="flex w-full items-center gap-2 rounded-lg border border-sidebar-border px-3 py-2 text-left hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60">
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-medium" title={active?.name}>{active?.is_personal ? "Personal workspace" : active?.name ?? "Select organization"}</span>
          <span className="block text-xs capitalize text-muted-foreground">{isSwitching ? "Switching…" : active?.role?.replaceAll("_", " ")}</span>
        </span><ChevronsUpDown className="size-4 shrink-0" aria-hidden="true" />
      </button>
    </DropDrawerTrigger>
    <DropDrawerContent align="start" className="min-w-64">
      <DropDrawerLabel>Current organization: {active?.name ?? "none"}</DropDrawerLabel>
      {organizations.map((org) => <DropDrawerItem key={org.id} disabled={isSwitching} onClick={() => {
        if (org.id !== active?.id) void switchOrganization(org.id).catch((error: unknown) => toast.error(error instanceof Error ? error.message : "Could not switch organization. Try again."));
      }}><span className="flex w-full items-center gap-2"><span className="min-w-0 flex-1 break-words">{org.name}</span>{org.id === active?.id && <Check className="size-4" aria-label="Selected" />}</span></DropDrawerItem>)}
      {(!workspaceOnly || canManage) && <DropDrawerSeparator />}
      {!workspaceOnly && <DropDrawerItem icon={<Plus />} onClick={() => void router.navigate({ to: "/organizations/create" })}>Create organization</DropDrawerItem>}
      {canManage && <DropDrawerItem icon={<Settings />} onClick={() => void router.navigate({ to: "/admin/organization/settings" })}>Organization settings</DropDrawerItem>}
    </DropDrawerContent>
  </DropDrawer>;
}
