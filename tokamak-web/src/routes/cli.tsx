import { createFileRoute, Link } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";
import { AppShell } from "@/components/workspace/app-shell";
import { CodeBlock } from "@/components/common/code-block";
import { ApiSetup } from "@/components/profile/api-setup";
import { ByokSetupCards } from "@/components/providers/byok-surfaces";
import { apiOrigin } from "@/lib/api-origin";
import { cliCommandName } from "@/lib/cli-command";
import { useOrganizationStore } from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";

function CliPage() {
  const { organizations, activeOrganizationId } = useOrganizationStore();
  const userId = useAuth((s) => s.user?.id);
  const organization = organizations.find((o) => o.id === activeOrganizationId);
  const origin = window.location.origin;
  const endpoint = apiOrigin().replace(/\/$/, "");
  // `tokamak-stag` on staging, `tokamak-dev` on dev, `tokamak` elsewhere: each band
  // binary keeps its own config dir, so the command must match this deployment.
  const cli = cliCommandName();
  return (
    <AppShell contentWidth="wide">
      <div className="min-w-0 space-y-8">
        <PageHeader
          as="h1"
          title="Setup guide"
          description={`Connect to this deployment using your own API key or the Tokamak CLI. Current workspace: ${organization?.name ?? "choose an organization"}.`}
        />
        <ByokSetupCards key={`byok:${userId}:${activeOrganizationId}`} cli={cli} />
        <section className="space-y-2" aria-labelledby="setup-key">
          <h2 id="setup-key" className="text-lg font-semibold">
            1. Choose a payer and create a key
          </h2>
          <p className="text-sm text-muted-foreground">
            Your key belongs to you. Its payer stays fixed when you switch
            organizations. An optional default team attributes requests to that
            team’s shared budgets; you must remain a member.
          </p>
          <Link to="/account/api-keys" hash="create-key" className="underline">
            Create API key
          </Link>
        </section>
        <ApiSetup
          key={`${userId}:${activeOrganizationId}`}
          organizationName={organization?.name ?? "your current organization"}
        />
        <section className="min-w-0 space-y-4" aria-labelledby="setup-cli">
          <h2 id="setup-cli" className="text-lg font-semibold">
            Use the Tokamak CLI
          </h2>
          <p className="text-sm text-muted-foreground">
            The installer uses binaries published by this deployment. If
            downloads are unavailable, ask your operator to publish the CLI
            artifacts. Choose your operating system:
          </p>
          <details open>
            <summary className="cursor-pointer font-medium">
              macOS / Linux installation
            </summary>
            <div className="mt-2">
              <CodeBlock>{`curl -fsSL '${origin}/install.sh' | bash`}</CodeBlock>
            </div>
          </details>
          <details>
            <summary className="cursor-pointer font-medium">
              Windows PowerShell installation
            </summary>
            <div className="mt-2">
              <CodeBlock>{`iwr -useb '${origin}/install.ps1' | iex`}</CodeBlock>
            </div>
          </details>
          <h3 className="font-semibold">Authenticate to this deployment</h3>
          <p className="text-sm text-muted-foreground">
            Approve the browser sign-in and check the account, endpoint and
            payer before launching an agent. CLI authentication creates its own
            credential; it does not reuse the key above.
          </p>
          <CodeBlock>{`${cli} auth --api-url '${endpoint}'\n${cli} auth status`}</CodeBlock>
          <h3 className="font-semibold">Launch an agent</h3>
          <p className="text-sm text-muted-foreground">
            Choose one command. Requests can consume your payer’s credit and are
            subject to access and budget checks.
          </p>
          <CodeBlock>{`${cli} launch claude\n# Or:\n${cli} launch codex`}</CodeBlock>
          <p className="text-sm">
            Use <code>{cli} --help</code> for supported commands, or{" "}
            <code>{cli} auth logout</code> to revoke the CLI credential.
          </p>
        </section>
      </div>
    </AppShell>
  );
}

export const Route = createFileRoute("/cli")({ component: CliPage });
