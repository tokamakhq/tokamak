import { useEffect, useState } from "react";
import { Badge, Button, Input, Switch } from "@tokamak/ui";
import { Check, Copy, Globe, Loader2, RefreshCw, Trash2 } from "lucide-react";
import { ErrorBanner, Panel } from "@tokamak/analytics";

import { organizationActiveService, type OrganizationDomain } from "@/services/admin-service";
import { domainBadge, normalizeDomainInput, sortDomains } from "./verified-domains-model";

const badgeClass: Record<string, string> = {
  verified: "border-success/30 bg-success/10 text-success",
  pending: "border-warning/30 bg-warning/10 text-warning",
  warning: "border-destructive/30 bg-destructive/10 text-destructive",
};

// VerifiedDomainsSection is the organization's email-domain auto-join, gated on
// proof of control: an admin adds a domain, publishes the TXT record shown,
// verifies it, and only then may switch auto-join on. Verified domains are
// re-checked; a record removed for longer than the grace period returns the
// domain to pending and auto-join stops. Members already enrolled stay.
export function VerifiedDomainsSection({ onChanged }: { onChanged?: () => void }) {
  const [domains, setDomains] = useState<OrganizationDomain[] | null>(null);
  const [input, setInput] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [copied, setCopied] = useState<string | null>(null);

  // The parent keys this panel on the active organization, so switching
  // organizations remounts it. reloads re-reads the list after an action; a
  // response that lands after unmount or a newer reload is ignored.
  const [reloads, setReloads] = useState(0);
  useEffect(() => {
    let live = true;
    organizationActiveService
      .listDomains()
      .then((rows) => {
        if (live) setDomains(sortDomains(rows));
      })
      .catch((err: unknown) => {
        if (!live) return;
        setError(err instanceof Error ? err.message : "Could not load domains.");
        setDomains([]);
      });
    return () => {
      live = false;
    };
  }, [reloads]);
  const load = () => setReloads((n) => n + 1);

  async function run(key: string, action: () => Promise<string | void>) {
    setBusy(key);
    setError(null);
    setNotice(null);
    try {
      const message = await action();
      if (message) setNotice(message);
      onChanged?.();
    } catch (err) {
      setError(err instanceof Error ? err.message : "The request failed.");
    } finally {
      setBusy(null);
      load();
    }
  }

  function add() {
    const domain = normalizeDomainInput(input);
    if (!domain) return;
    void run("add", async () => {
      await organizationActiveService.addDomain(domain);
      setInput("");
      return `Added ${domain}. Publish the TXT record below, then select Verify.`;
    });
  }

  async function copy(value: string) {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(value);
      setTimeout(() => setCopied((current) => (current === value ? null : current)), 1500);
    } catch {
      setError("Copy failed; select the value and copy it manually.");
    }
  }

  const anyAutoJoin = domains?.some((d) => d.auto_join) ?? false;

  return (
    <Panel
      title="Verified domains"
      description="Prove your organization controls an email domain, then let people who sign in with a verified address on it join automatically as members."
    >
      {error && <ErrorBanner message={error} />}
      {notice && (
        <p role="status" className="mb-3 rounded-md border border-success/30 bg-success/10 p-2 text-xs text-success">
          {notice}
        </p>
      )}
      <form
        className="mb-4 flex flex-wrap items-center gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          add();
        }}
      >
        <Globe className="size-4 text-muted-foreground" aria-hidden />
        <Input
          aria-label="Domain to verify"
          value={input}
          onChange={(event) => setInput(event.target.value)}
          placeholder="example.com"
          className="h-8 max-w-xs text-sm"
        />
        <Button type="submit" size="sm" disabled={busy !== null || !normalizeDomainInput(input)}>
          {busy === "add" && <Loader2 className="mr-2 size-3 animate-spin" />}
          Add domain
        </Button>
      </form>

      {domains === null ? (
        <p role="status" className="text-sm text-muted-foreground">Loading domains…</p>
      ) : domains.length === 0 ? (
        <p className="text-sm text-muted-foreground">
          No domains yet. Public email providers such as gmail.com cannot be claimed.
        </p>
      ) : (
        <ul className="divide-y rounded-md border" aria-label="Organization domains">
          {domains.map((domain) => {
            const badge = domainBadge(domain);
            const verified = domain.status === "verified";
            return (
              <li key={domain.id} className="space-y-3 p-3" data-domain={domain.domain}>
                <div className="flex flex-wrap items-center gap-3">
                  <span className="font-mono text-sm font-medium">{domain.domain}</span>
                  <Badge variant="outline" className={badgeClass[badge.tone]}>{badge.label}</Badge>
                  <div className="ml-auto flex items-center gap-3">
                    <label className="flex items-center gap-2 text-xs" htmlFor={`auto-join-${domain.id}`}>
                      Auto-join
                      <Switch
                        id={`auto-join-${domain.id}`}
                        checked={domain.auto_join}
                        disabled={!verified || busy !== null}
                        onCheckedChange={(on) =>
                          void run(`auto-${domain.id}`, async () => {
                            await organizationActiveService.setDomainAutoJoin(domain.id, on);
                            return on ? `New sign-ins from @${domain.domain} now join as members.` : `Auto-join is off for @${domain.domain}.`;
                          })
                        }
                      />
                    </label>
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={busy !== null}
                      onClick={() =>
                        void run(`verify-${domain.id}`, async () => {
                          await organizationActiveService.verifyDomain(domain.id);
                          return `${domain.domain} is verified.`;
                        })
                      }
                    >
                      {busy === `verify-${domain.id}` ? <Loader2 className="mr-2 size-3 animate-spin" /> : <RefreshCw className="mr-2 size-3" />}
                      {verified ? "Check again" : "Verify"}
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      aria-label={`Remove ${domain.domain}`}
                      disabled={busy !== null}
                      onClick={() => {
                        if (!confirm(`Remove ${domain.domain}? People who already joined through it stay members.`)) return;
                        void run(`remove-${domain.id}`, async () => {
                          await organizationActiveService.removeDomain(domain.id);
                          return `Removed ${domain.domain}.`;
                        });
                      }}
                    >
                      <Trash2 className="size-4" />
                    </Button>
                  </div>
                </div>
                {(!verified || domain.failing_since) && (
                  <div className="rounded-md bg-muted/40 p-3 text-xs">
                    <p className="mb-2 text-muted-foreground">
                      Add this TXT record at your DNS provider. It can take a few minutes to be visible.
                    </p>
                    <dl className="grid grid-cols-[5rem_1fr_auto] items-center gap-x-2 gap-y-1">
                      <dt className="text-muted-foreground">Type</dt>
                      <dd className="font-mono">TXT</dd>
                      <span />
                      <dt className="text-muted-foreground">Name</dt>
                      <dd className="break-all font-mono">{domain.record_name}</dd>
                      <CopyButton value={domain.record_name} copied={copied} onCopy={copy} label="name" />
                      <dt className="text-muted-foreground">Value</dt>
                      <dd className="break-all font-mono">{domain.record_value}</dd>
                      <CopyButton value={domain.record_value} copied={copied} onCopy={copy} label="value" />
                    </dl>
                    {domain.last_check_error && (
                      <p className="mt-2 text-destructive">Last check: {domain.last_check_error}</p>
                    )}
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      )}

      {anyAutoJoin && (
        <div className="mt-4 flex flex-wrap items-center gap-2">
          <Button
            size="sm"
            variant="outline"
            disabled={busy !== null}
            onClick={() => {
              if (!confirm("Enroll every existing user whose email is on an auto-join domain?")) return;
              void run("backfill", async () => {
                const { created } = await organizationActiveService.backfillMembers();
                return created === 0 ? "All matching users are already members." : `Enrolled ${created} user${created === 1 ? "" : "s"}.`;
              });
            }}
          >
            {busy === "backfill" && <Loader2 className="mr-2 size-3 animate-spin" />}
            Enroll existing users now
          </Button>
        </div>
      )}
    </Panel>
  );
}

function CopyButton({ value, copied, onCopy, label }: { value: string; copied: string | null; onCopy: (v: string) => void; label: string }) {
  return (
    <Button type="button" size="sm" variant="ghost" className="h-6 px-2" aria-label={`Copy record ${label}`} onClick={() => onCopy(value)}>
      {copied === value ? <Check className="size-3" /> : <Copy className="size-3" />}
    </Button>
  );
}
