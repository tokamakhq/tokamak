import { useEffect, useState } from "react";
import { Button, Input } from "@tokamak/ui";
import { Panel } from "@tokamak/analytics";
import { useAuth } from "@/stores/auth-store";
import {
  resolveActiveOrganization,
  useOrganizationStore,
} from "@/stores/organization-store";
import {
  PlatformPermissions,
  useOrgPermission,
} from "@/stores/platform-rbac-store";
import {
  economicsService,
  type GitHubMapping,
  type GitHubEvidence,
} from "@/services/economics-service";

export function GitHubEconomics() {
  const org = useOrganizationStore(
    (s) =>
      resolveActiveOrganization(s.organizations, s.activeOrganizationId)?.id,
  );
  const user = useAuth((s) => s.user?.id);
  const allowed = useOrgPermission(PlatformPermissions.OrgAdmin, org);
  if (!allowed || !org) return null;
  return <GitHubPanel key={`${user}:${org}`} org={org} />;
}
function GitHubPanel({ org }: { org: number }) {
  const [mappings, setMappings] = useState<GitHubMapping[]>([]),
    [evidence, setEvidence] = useState<GitHubEvidence[]>([]);
  const [configured, setConfigured] = useState(false),
    [error, setError] = useState<string>(),
    [refresh, setRefresh] = useState(0),
    [busy, setBusy] = useState(false);
  const [installation, setInstallation] = useState(""),
    [reporter, setReporter] = useState(""),
    [checks, setChecks] = useState("");
  useEffect(() => {
    let live = true;
    setError(undefined);
    Promise.all([economicsService.mappings(), economicsService.evidence()])
      .then(([m, e]) => {
        if (live && m.organization_id === org && e.organization_id === org) {
          setMappings(m.data);
          setEvidence(e.data);
          setConfigured(m.configured);
        }
      })
      .catch(() => {
        if (live) setError("Could not load GitHub evidence.");
      });
    return () => {
      live = false;
    };
  }, [org, refresh]);
  async function approve() {
    setBusy(true);
    setError(undefined);
    try {
      await economicsService.map({
        installation_id: Number(installation),
        reporter_ns: reporter.trim(),
        required_checks: checks
          .split(",")
          .map((x) => x.trim())
          .filter(Boolean),
      });
      setRefresh((n) => n + 1);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Approval failed");
    } finally {
      setBusy(false);
    }
  }
  return (
    <Panel
      title="GitHub delivery evidence"
      description="Link AI run costs to PRs. Acceptance requires merge, required CI checks and 14 days without an observed revert."
    >
      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
      {!configured ? (
        <p className="text-sm text-muted-foreground">
          The GitHub App is not configured for this deployment. An operator must
          approve the installation for your organization before you connect it.
        </p>
      ) : (
        <div className="space-y-3">
          <div className="grid gap-3 md:grid-cols-3">
            <label className="text-sm">
              Installation ID
              <Input
                value={installation}
                onChange={(e) => setInstallation(e.target.value)}
                inputMode="numeric"
              />
            </label>
            <label className="text-sm">
              Permitted run reporter
              <Input
                value={reporter}
                onChange={(e) => setReporter(e.target.value)}
                placeholder="user:42 or key UUID namespace"
              />
            </label>
            <label className="text-sm">
              Required CI checks
              <Input
                value={checks}
                onChange={(e) => setChecks(e.target.value)}
                placeholder="build, test"
              />
            </label>
          </div>
          <p className="text-xs text-muted-foreground">
            Only this reporter’s runs can be linked. Enter exact check names
            separated by commas. Existing approvals are immutable.
          </p>
          <Button
            disabled={
              busy || !/^\d+$/.test(installation) || !reporter || !checks
            }
            onClick={() => void approve()}
          >
            Approve installation
          </Button>
          {mappings.map((m) => (
            <p key={m.installation_id} className="text-sm">
              Installation {m.installation_id} · {m.reporter_ns} ·{" "}
              {m.required_checks.join(", ")}
            </p>
          ))}
        </div>
      )}
      <div className="mt-4 space-y-2">
        {evidence.map((e) => (
          <div
            key={`${e.installation_id}:${e.repository}:${e.pr_number}`}
            className="flex flex-wrap justify-between gap-2 border-t py-2 text-sm"
          >
            <a
              className="underline"
              href={`https://github.com/${e.repository}/pull/${e.pr_number}`}
              target="_blank"
              rel="noreferrer"
            >
              {e.repository} #{e.pr_number}
            </a>
            <span>
              {e.state} · CI {e.ci_green ? "green" : "pending or failing"}
            </span>
          </div>
        ))}
        {configured && !evidence.length && (
          <p className="text-sm text-muted-foreground">
            No PR evidence yet. Add a Tokamak run link to a PR in an approved
            installation.
          </p>
        )}
      </div>
    </Panel>
  );
}
