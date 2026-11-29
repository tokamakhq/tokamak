import { Link, useLocation } from "@tanstack/react-router";
import { Avatar, AvatarFallback, AvatarImage, accountInitials } from "@tokamak/ui";
import { ACCOUNT_HREF, visibleAccountSections } from "@/components/workspace/nav-model";
import { useAuth } from "@/stores/auth-store";
import { useOrgFeatures } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";

// AccountNav heads every page of the Account area: whose pages these are, then
// their sections. It names the person rather than the organization because
// nothing here is the organization's — keys, profile and preferences follow
// the person into every organization they belong to.
export function AccountNav() {
  const { pathname } = useLocation();
  const user = useAuth((s) => s.user);
  const name = user?.name || user?.email || "Account";
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const features = useOrgFeatures(resolveActiveOrganization(organizations, activeOrganizationId)?.id);
  const isActive = (href: string) =>
    href === ACCOUNT_HREF ? pathname === ACCOUNT_HREF || pathname === `${ACCOUNT_HREF}/` : pathname === href || pathname.startsWith(`${href}/`);
  return (
    <div className="space-y-5">
      <div className="flex items-center gap-4">
        <Avatar className="size-12">
          {user?.avatar ? <AvatarImage src={user.avatar} alt="" /> : null}
          <AvatarFallback className="text-sm font-semibold" aria-hidden="true">{accountInitials(name)}</AvatarFallback>
        </Avatar>
        <div className="min-w-0">
          <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Account</p>
          <p className="truncate text-xl font-semibold leading-tight">{name}</p>
          <p className="mt-0.5 text-sm text-muted-foreground">
            {user?.email && user.email !== name ? `${user.email} · ` : ""}Yours in every organization you belong to.
          </p>
        </div>
      </div>
      <nav aria-label="Account sections" className="flex flex-wrap gap-2 border-b pb-3">
        {visibleAccountSections(features.features).map((section) => {
          const active = isActive(section.href);
          const Icon = section.icon;
          return (
            <Link
              key={section.id}
              to={section.href}
              aria-current={active ? "page" : undefined}
              className={`inline-flex items-center gap-1.5 rounded-md px-3 py-2 text-sm ${active ? "bg-muted font-medium" : "text-muted-foreground hover:bg-muted hover:text-foreground"}`}
            >
              <Icon className="size-4" aria-hidden />
              {section.title}
            </Link>
          );
        })}
      </nav>
    </div>
  );
}
