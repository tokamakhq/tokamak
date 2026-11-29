import { useEffect, useState } from "react";
import { Badge, Button, Checkbox, Input, Label, RadioGroup, RadioGroupItem, Switch } from "@tokamak/ui";
import { Check, Copy, KeyRound, Loader2, Trash2 } from "lucide-react";
import { ErrorBanner, Panel } from "@tokamak/analytics";

import { organizationActiveService, type SSOState } from "@/services/admin-service";
import { draftFrom, toInput, validateDraft, verifiedDomainNames, type SSODraft } from "./sso-model";

// SSOSection connects the organization's own identity provider (OIDC or SAML)
// for its verified domains. People on those domains choose "Continue with
// single sign-on" at sign-in; with "Require single sign-on" on, every other
// way in is refused for them. The provider may only vouch for addresses on
// the chosen domains — any other address it asserts is refused.
export function SSOSection({ domainsVersion }: { domainsVersion: number }) {
  const [state, setState] = useState<SSOState | null>(null);
  const [verified, setVerified] = useState<string[]>([]);
  const [draft, setDraft] = useState<SSODraft | null>(null);
  const [busy, setBusy] = useState<"save" | "delete" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [copied, setCopied] = useState<string | null>(null);

  // The parent keys this panel on the active organization, so switching
  // organizations remounts it. It reloads when the verified domains change in
  // the panel above or after a removal; a response that lands after unmount or
  // a newer reload is ignored.
  const [reloads, setReloads] = useState(0);
  useEffect(() => {
    let live = true;
    Promise.all([organizationActiveService.getSSO(), organizationActiveService.listDomains()])
      .then(([sso, domains]) => {
        if (!live) return;
        const names = verifiedDomainNames(domains);
        setState(sso);
        setVerified(names);
        setDraft(draftFrom(sso.connection, names));
      })
      .catch((err: unknown) => {
        if (live) setError(err instanceof Error ? err.message : "Could not load single sign-on.");
      });
    return () => {
      live = false;
    };
  }, [domainsVersion, reloads]);

  const connection = state?.connection ?? null;
  const sp = state?.service_provider;

  async function save() {
    if (!draft) return;
    const problem = validateDraft(draft, connection);
    if (problem) {
      setError(problem);
      return;
    }
    setBusy("save");
    setError(null);
    setNotice(null);
    try {
      const next = await organizationActiveService.saveSSO(toInput(draft));
      setState(next);
      setDraft(draftFrom(next.connection, verified));
      setNotice(draft.enabled ? "Single sign-on is saved. People on these domains can now choose “Continue with single sign-on”." : "Single sign-on is saved and switched off.");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not save single sign-on.");
    } finally {
      setBusy(null);
    }
  }

  async function remove() {
    if (!confirm("Remove single sign-on? People who signed in through it keep their accounts and memberships, and sign in another way.")) return;
    setBusy("delete");
    setError(null);
    try {
      await organizationActiveService.deleteSSO();
      setNotice("Single sign-on was removed.");
      setReloads((n) => n + 1);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not remove single sign-on.");
    } finally {
      setBusy(null);
    }
  }

  async function copy(value: string) {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(value);
      setTimeout(() => setCopied((c) => (c === value ? null : c)), 1500);
    } catch {
      setError("Copy failed; select the value and copy it manually.");
    }
  }

  const set = (patch: Partial<SSODraft>) => setDraft((d) => (d ? { ...d, ...patch } : d));

  return (
    <Panel
      title="Single sign-on"
      description="Let people on your verified domains sign in with your organization's own identity provider (OIDC or SAML), and optionally require it."
    >
      {error && <ErrorBanner message={error} />}
      {notice && (
        <p role="status" className="mb-3 rounded-md border border-success/30 bg-success/10 p-2 text-xs text-success">
          {notice}
        </p>
      )}
      {!state || !draft ? (
        <p role="status" className="text-sm text-muted-foreground">Loading single sign-on…</p>
      ) : verified.length === 0 && !connection ? (
        <p className="text-sm text-muted-foreground">Verify a domain under Verified domains first. Single sign-on only covers verified domains.</p>
      ) : (
        <form
          className="space-y-5"
          onSubmit={(event) => {
            event.preventDefault();
            void save();
          }}
        >
          {connection && (
            <div className="flex flex-wrap items-center gap-2 text-sm">
              <KeyRound className="size-4 text-muted-foreground" aria-hidden />
              <span className="font-medium">{connection.display_name}</span>
              <Badge variant="outline">{connection.protocol.toUpperCase()}</Badge>
              <Badge variant="outline" className={connection.enabled ? "border-success/30 bg-success/10 text-success" : ""}>
                {connection.enabled ? "On" : "Off"}
              </Badge>
              {connection.enforced && connection.enabled && <Badge variant="outline" className="border-warning/30 bg-warning/10 text-warning">Required</Badge>}
            </div>
          )}

          <fieldset className="space-y-2">
            <legend className="text-sm font-medium">Protocol</legend>
            <RadioGroup value={draft.protocol} onValueChange={(v) => set({ protocol: v as SSODraft["protocol"] })} className="flex gap-6">
              <label className="flex items-center gap-2 text-sm"><RadioGroupItem value="oidc" aria-label="OpenID Connect" />OpenID Connect</label>
              <label className="flex items-center gap-2 text-sm"><RadioGroupItem value="saml" aria-label="SAML 2.0" />SAML 2.0</label>
            </RadioGroup>
          </fieldset>

          {sp && (
            <div className="rounded-md bg-muted/40 p-3 text-xs">
              <p className="mb-2 text-muted-foreground">
                {draft.protocol === "oidc"
                  ? "Register Tokamak at your identity provider as a confidential web application with this redirect URI:"
                  : "Register Tokamak at your identity provider as a SAML service provider. Send the email address as the NameID (email format) or an “email” attribute:"}
              </p>
              <dl className="grid grid-cols-[8rem_1fr_auto] items-center gap-x-2 gap-y-1">
                {(draft.protocol === "oidc"
                  ? [["Redirect URI", sp.redirect_uri]]
                  : [["Entity ID", sp.entity_id], ["ACS URL", sp.acs_url], ["SP metadata", sp.metadata_url]]
                ).map(([label, value]) => (
                  <div key={label} className="contents">
                    <dt className="text-muted-foreground">{label}</dt>
                    <dd className="break-all font-mono">{value}</dd>
                    <Button type="button" size="sm" variant="ghost" className="h-6 px-2" aria-label={`Copy ${label}`} onClick={() => void copy(value)}>
                      {copied === value ? <Check className="size-3" /> : <Copy className="size-3" />}
                    </Button>
                  </div>
                ))}
              </dl>
            </div>
          )}

          <div className="grid gap-4 sm:grid-cols-2">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="sso-display-name">Button name</Label>
              <Input id="sso-display-name" value={draft.displayName} placeholder="Acme SSO" onChange={(e) => set({ displayName: e.target.value })} />
            </div>
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="sso-metadata-url">{draft.protocol === "oidc" ? "OpenID discovery URL" : "SAML metadata URL"}</Label>
              <Input
                id="sso-metadata-url"
                value={draft.metadataUrl}
                placeholder={draft.protocol === "oidc" ? "https://idp.example.com/.well-known/openid-configuration" : "https://idp.example.com/saml/metadata"}
                onChange={(e) => set({ metadataUrl: e.target.value })}
              />
            </div>
            {draft.protocol === "oidc" && (
              <>
                <div className="flex flex-col gap-1.5">
                  <Label htmlFor="sso-client-id">Client ID</Label>
                  <Input id="sso-client-id" value={draft.clientId} onChange={(e) => set({ clientId: e.target.value })} />
                </div>
                <div className="flex flex-col gap-1.5">
                  <Label htmlFor="sso-client-secret">Client secret</Label>
                  <Input
                    id="sso-client-secret"
                    type="password"
                    autoComplete="new-password"
                    value={draft.clientSecret}
                    placeholder={connection?.protocol === "oidc" ? "Leave blank to keep the current secret" : ""}
                    onChange={(e) => set({ clientSecret: e.target.value })}
                  />
                </div>
              </>
            )}
          </div>

          <fieldset className="space-y-2">
            <legend className="text-sm font-medium">Domains</legend>
            <div className="flex flex-wrap gap-4">
              {Array.from(new Set([...verified, ...draft.domains])).map((name) => (
                <label key={name} className="flex items-center gap-2 font-mono text-sm">
                  <Checkbox
                    checked={draft.domains.includes(name)}
                    onCheckedChange={(on) => set({ domains: on ? [...draft.domains, name] : draft.domains.filter((d) => d !== name) })}
                    aria-label={`Use single sign-on for ${name}`}
                  />
                  {name}
                </label>
              ))}
            </div>
          </fieldset>

          <div className="space-y-3">
            <label className="flex items-center justify-between gap-4 text-sm" htmlFor="sso-enabled">
              <span>Allow single sign-on</span>
              <Switch id="sso-enabled" checked={draft.enabled} onCheckedChange={(on) => set({ enabled: on })} />
            </label>
            <label className="flex items-center justify-between gap-4 text-sm" htmlFor="sso-enforced">
              <span>
                Require single sign-on
                <span className="block text-xs text-muted-foreground">
                  Refuse password, emailed code, Google and Microsoft sign-ins for these domains, including for admins.
                </span>
              </span>
              <Switch id="sso-enforced" checked={draft.enforced} disabled={!draft.enabled} onCheckedChange={(on) => set({ enforced: on })} />
            </label>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <Button type="submit" size="sm" disabled={busy !== null}>
              {busy === "save" && <Loader2 className="mr-2 size-3 animate-spin" />}
              {connection ? "Save changes" : "Connect identity provider"}
            </Button>
            {connection && (
              <Button type="button" size="sm" variant="ghost" disabled={busy !== null} onClick={() => void remove()}>
                <Trash2 className="mr-2 size-4" />
                Remove
              </Button>
            )}
          </div>
        </form>
      )}
    </Panel>
  );
}
