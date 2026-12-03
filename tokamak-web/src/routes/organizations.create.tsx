import { createFileRoute, Link } from "@tanstack/react-router";
import { useRef, useState } from "react";
import { useBillingEnabled } from "@/stores/deployment-store";
import { ArrowLeft, ArrowRight, Building2, Check, KeyRound, Loader2, Users, Wallet } from "lucide-react";
import { BrandLogo, Button, Card, CardContent, CardDescription, CardFooter, CardHeader, Input, Label } from "@tokamak/ui";
import { useOrganizationStore } from "@/stores/organization-store";
import { organizationService } from "@/services/organization-service";

function CreateOrganizationPage() {
  const switchOrganization = useOrganizationStore((s) => s.switchOrganization);
  const hasOrganizations = useOrganizationStore((s) => s.organizations.length > 0);
  const nameInput = useRef<HTMLInputElement>(null);
  const billingEnabled = useBillingEnabled();
  const [name, setName] = useState("");
  const [createdId, setCreatedId] = useState<number | null>(null);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (pending) return;
    if (createdId === null && !name.trim()) {
      setError("Enter an organization name.");
      nameInput.current?.focus();
      return;
    }
    setPending(true);
    setError(null);
    let id = createdId;
    try {
      if (id === null) {
        const org = await organizationService.create(name.trim());
        id = org.id;
        setCreatedId(id);
      }
      // The server asserts the new context before a full reload invalidates
      // every scoped cache. Retrying this step never creates another org.
      await switchOrganization(id, { retryOnPendingMembership: true });
    } catch (err) {
      setError(id !== null ? "Organization created; switching is still pending. Retry switching to continue." : err instanceof Error ? err.message : "Could not create organization. Try again.");
    } finally { setPending(false); }
  }
  return (
    <div className="min-h-svh bg-background text-foreground">
      <header className="border-b">
        <div className="mx-auto flex h-16 max-w-6xl items-center justify-between px-4 sm:px-8">
          <BrandLogo wordmark="Tokamak" size="lg" />
          {hasOrganizations && (
            <Button variant="link" asChild className="px-0 text-muted-foreground">
              <Link to="/"><ArrowLeft aria-hidden="true" />Back to Home</Link>
            </Button>
          )}
        </div>
      </header>

      <main className="mx-auto w-full max-w-2xl px-4 py-8 sm:py-14">
        <Card className="gap-0 overflow-hidden py-0 shadow-sm">
          <CardHeader className="gap-4 p-6 sm:p-8">
            <div className="flex size-12 items-center justify-center rounded-xl border border-primary/20 bg-primary/10 text-primary">
              {createdId !== null ? <Check className="size-6" aria-hidden="true" /> : <Building2 className="size-6" aria-hidden="true" />}
            </div>
            <div className="space-y-2">
              <h1 className="text-2xl font-semibold tracking-tight sm:text-3xl">
                {createdId !== null ? "Your organization is created" : "Create organization"}
              </h1>
              <CardDescription className="text-sm leading-relaxed sm:text-base">
                {createdId !== null
                  ? "Once switching succeeds, you’ll land on your new organization’s Home page."
                  : "Bring your team, API access, and shared credit together in one place."}
              </CardDescription>
            </div>
          </CardHeader>

          <form onSubmit={submit} noValidate aria-busy={pending}>
            <CardContent className="space-y-7 px-6 pb-8 sm:px-8">
              <div className="space-y-2.5">
                <Label htmlFor="organization-name">Organization name</Label>
                <Input
                  ref={nameInput}
                  id="organization-name"
                  name="organizationName"
                  value={name}
                  onChange={(event) => {
                    setName(event.target.value);
                    setError(null);
                  }}
                  disabled={createdId !== null || pending}
                  aria-invalid={Boolean(error)}
                  aria-describedby={`organization-name-help${error ? " create-org-error" : ""}`}
                  placeholder="e.g. Acme Studio"
                  autoComplete="organization"
                  autoFocus
                  required
                  maxLength={255}
                  className="h-12 bg-background text-base md:text-base"
                />
                <p id="organization-name-help" className="text-sm leading-relaxed text-muted-foreground">
                  Use a name your team will recognize.
                </p>
              </div>

              <section aria-labelledby="organization-next-steps" className="rounded-xl border bg-muted/30 p-4 sm:p-5">
                <h2 id="organization-next-steps" className="text-sm font-medium">What happens next</h2>
                <ul className="mt-4 space-y-4">
                  {[
                    { icon: Users, title: "Invite your team", description: "Add members and organize them into teams." },
                    { icon: KeyRound, title: "Connect your apps", description: "Create API keys for your new organization." },
                    billingEnabled
                      ? { icon: Wallet, title: "Manage credit and budgets", description: "Add shared credit and set usage limits." }
                      : { icon: Wallet, title: "Set budgets", description: "Set usage limits for the organization and its teams." },
                  ].map(({ icon: Icon, title, description }) => (
                    <li key={title} className="flex gap-3">
                      <Icon className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                      <div className="min-w-0 space-y-1">
                        <p className="text-sm font-medium">{title}</p>
                        <p className="text-sm leading-relaxed text-muted-foreground">{description}</p>
                      </div>
                    </li>
                  ))}
                </ul>
              </section>

              {error && <p id="create-org-error" role="alert" className="rounded-lg border border-destructive/20 bg-destructive/5 p-3 text-sm leading-relaxed text-destructive">{error}</p>}
              <p role="status" className="text-sm leading-relaxed text-muted-foreground">
                {pending
                  ? createdId !== null ? "Opening your organization. This may take a few seconds…" : "Creating your organization…"
                  : createdId !== null
                    ? "You’re the owner. Retry switching to open your organization."
                    : hasOrganizations
                      ? "You’ll be the owner. Your other organizations and their credit stay separate."
                      : "You’ll be the owner. Invite your team after creating your organization."}
              </p>
            </CardContent>

            <CardFooter className="flex flex-col-reverse gap-3 border-t bg-muted/20 p-6 sm:flex-row sm:justify-end sm:px-8">
              {hasOrganizations && (
                <Button type="button" variant="outline" size="lg" disabled={pending} className="w-full sm:w-auto" asChild={!pending}>
                  {pending ? "Cancel" : <Link to="/">Cancel</Link>}
                </Button>
              )}
              <Button type="submit" size="lg" disabled={pending} aria-describedby={error ? "create-org-error" : undefined} className="w-full sm:w-auto">
                {pending && <Loader2 className="animate-spin" aria-hidden="true" />}
                {pending ? (createdId !== null ? "Opening organization…" : "Creating organization…") : createdId !== null ? "Retry switch" : "Create organization"}
                {!pending && <ArrowRight aria-hidden="true" />}
              </Button>
            </CardFooter>
          </form>
        </Card>
      </main>
    </div>
  );
}
export const Route = createFileRoute("/organizations/create")({ component: CreateOrganizationPage });
