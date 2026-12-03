import { useState } from "react";
import { Button, Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@tokamak/ui";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { useBillingEnabled } from "@/stores/deployment-store";

export function OrganizationWelcome() {
  const { organizations, activeOrganizationId, switchOrganization, isSwitching } = useOrganizationStore();
  const open = useAuth((state) => state.showOrganizationWelcome);
  const dismiss = useAuth((state) => state.dismissOrganizationWelcome);
  const [error, setError] = useState<string | null>(null);
  const sharedCount = organizations.filter((organization) => !organization.is_personal).length;
  const personalOnly = organizations.length === 1 && organizations[0].is_personal;
  const billingEnabled = useBillingEnabled();

  async function select(organizationId: number) {
    setError(null);
    dismiss();
    try {
      await switchOrganization(organizationId, { returnTo: window.location.pathname + window.location.search });
    } catch (failure) {
      useAuth.setState({ showOrganizationWelcome: true });
      setError(failure instanceof Error ? failure.message : "Could not switch organization. Please try again.");
    }
  }

  return <Dialog open={open && organizations.length > 0} onOpenChange={(value) => { if (!value && !isSwitching) dismiss(); }}>
    <DialogContent className="max-h-[85dvh] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>{personalOnly ? "Your personal account is ready" : "Choose your organization"}</DialogTitle>
        <DialogDescription>{personalOnly ? "1 organization · your personal account. You can create or join a shared organization whenever you need one." : `${organizations.length} organizations · ${sharedCount} shared. Your current selection is preserved.`} {billingEnabled ? "API keys, permissions, usage and billing stay separate in each organization." : "API keys, permissions and usage stay separate in each organization."}</DialogDescription>
      </DialogHeader>
      {!personalOnly && <div className="grid gap-2" aria-label="Your organizations">
        {organizations.map((organization) => <Button key={organization.id} variant="outline" disabled={isSwitching}
          aria-pressed={organization.id === activeOrganizationId} className="h-auto justify-between whitespace-normal py-3 text-left"
          onClick={() => void select(organization.id)}>
          <span>{organization.is_personal ? "Personal account" : organization.name}<span className="block text-xs capitalize text-muted-foreground">{organization.role?.replaceAll("_", " ")}</span></span>
          {organization.id === activeOrganizationId && <span className="ml-3 text-xs">Current</span>}
        </Button>)}
      </div>}
      {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      <Button disabled={isSwitching} onClick={dismiss}>{personalOnly ? "Get started" : "Continue with current organization"}</Button>
    </DialogContent>
  </Dialog>;
}

export function OrganizationSetup({ initialPending = false, excluded = false, onRetry }: { initialPending?: boolean; excluded?: boolean; onRetry: () => void }) {
  return <main className="mx-auto flex min-h-screen max-w-md flex-col justify-center gap-4 p-6">
    <h1 className="text-2xl font-semibold">{excluded ? "Organization access unavailable" : "Setting up your personal account"}</h1>
    <p role="status">{excluded ? "Your account is not eligible for automatic organization setup. Join an organization or contact an administrator." : (initialPending ? "Setting up your account and organizations. This can take up to 90 seconds…" : "Your organizations are not available yet. Retry account setup to continue.")}</p>
    <Button disabled={initialPending} onClick={onRetry}>Retry account setup</Button>
    <Button variant="outline" onClick={() => void useAuth.getState().logout()}>Sign out</Button>
  </main>;
}
