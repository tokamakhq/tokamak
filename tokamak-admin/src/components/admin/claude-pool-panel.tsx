import { useCallback, useEffect, useState } from "react";

import {
  claudePoolService,
  type ClaudePoolCredential,
  type ClaudePoolSettings,
  type PlatformOrganization,
} from "@/services/admin-service";

// The Claude Pool, per organization. This is the ONLY surface the pool has:
// a platform admin switches it on, picks the two policy answers, and registers
// setup-tokens. Members never see any of it — their `tokamak launch claude`
// simply gets served on the pool.
//
// Mirrors services/core/internal/handlers/claudepooladmin.

const btn =
  "inline-flex items-center justify-center rounded-md border border-border px-3 py-1.5 text-sm font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-50";
const btnPrimary =
  "inline-flex items-center justify-center rounded-md bg-primary px-3 py-1.5 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 disabled:opacity-50";
const input =
  "h-9 rounded-md border border-border bg-background px-3 text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50";
const select =
  "h-9 rounded-md border border-border bg-background px-2 text-sm";

function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

function fmtWhen(iso?: string | null): string {
  if (!iso) return "—";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? "—" : d.toLocaleString();
}

function fmtPct(v?: number | null): string {
  if (v === null || v === undefined) return "—";
  return `${Math.round(v * 100)}%`;
}

const STATUS_STYLE: Record<string, string> = {
  active: "bg-success/15 text-success",
  paused: "bg-warning/15 text-warning",
  invalid: "bg-destructive/15 text-destructive",
  revoked: "bg-muted text-muted-foreground",
};

export function ClaudePoolPanel({ org }: { org: PlatformOrganization }) {
  const [settings, setSettings] = useState<ClaudePoolSettings | null>(null);
  const [creds, setCreds] = useState<ClaudePoolCredential[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const [token, setToken] = useState("");
  const [alias, setAlias] = useState("");

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const s = await claudePoolService.getSettings(org.id);
      setSettings(s.data);
      if (s.data.platform_enabled) {
        const c = await claudePoolService.listCredentials(org.id);
        setCreds(c.data ?? []);
      } else {
        setCreds([]);
      }
    } catch (e) {
      setError(errText(e));
    } finally {
      setLoading(false);
    }
  }, [org.id]);

  useEffect(() => {
    void load();
  }, [load]);

  const run = async (fn: () => Promise<unknown>, ok?: string) => {
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await fn();
      if (ok) setNotice(ok);
      await load();
      return true;
    } catch (e) {
      setError(errText(e));
      return false;
    } finally {
      setBusy(false);
    }
  };

  const savePolicy = (patch: Partial<ClaudePoolSettings>) => {
    if (!settings) return;
    const next = { ...settings, ...patch };
    void run(
      () =>
        claudePoolService.updateSettings(org.id, {
          enabled: next.enabled,
          credential_order: next.credential_order,
        }),
      next.enabled
        ? `Claude Pool is on for “${org.name}”`
        : `Claude Pool is off for “${org.name}”`,
    );
  };

  const addCredential = async () => {
    const t = token.trim();
    if (!t) return;
    const ok = await run(
      () => claudePoolService.addCredential(org.id, { token: t, alias: alias.trim() || undefined }),
      "Token registered. Only its last four characters are stored in the clear.",
    );
    if (ok) {
      setToken("");
      setAlias("");
    }
  };

  const act = (c: ClaudePoolCredential, action: "pause" | "resume" | "revoke") => {
    if (action === "revoke" && !confirm(`Revoke “${c.alias || c.token_hint}”? This cannot be undone.`)) {
      return;
    }
    void run(() => claudePoolService.setCredentialStatus(org.id, c.id, action), `Credential ${action}d`);
  };

  if (loading && !settings) {
    return <p className="text-sm text-muted-foreground">Loading Claude Pool…</p>;
  }
  if (!settings) {
    return <p className="text-sm text-destructive">{error ?? "Could not load Claude Pool settings."}</p>;
  }

  return (
    <div className="mt-2 flex flex-col gap-3 rounded-md border border-border bg-muted/30 p-3">
      <div className="flex items-start justify-between gap-3">
        <div>
          <span className="text-sm font-semibold">Claude Pool</span>
          <p className="text-xs text-muted-foreground">
            Serve this organization&rsquo;s Claude traffic on registered Claude
            subscription setup-tokens instead of its Anthropic API key. Usage is
            metered, priced and billed exactly like API-key usage. Members see
            nothing; <code>tokamak launch claude</code> just works. When enabled, requests from
            Claude Code (and any Haiku request) use the pool; everything else
            uses the provider API key untouched.
          </p>
        </div>
        <label className="flex items-center gap-2 text-sm whitespace-nowrap">
          <input
            type="checkbox"
            checked={settings.enabled}
            disabled={busy || !settings.platform_enabled}
            onChange={(e) => savePolicy({ enabled: e.target.checked })}
            aria-label={`Claude Pool for ${org.name}`}
          />
          <span>{settings.enabled ? "On" : "Off"}</span>
        </label>
      </div>

      {!settings.platform_enabled && (
        <p className="rounded-md border border-warning/50 bg-warning/10 px-3 py-2 text-xs text-warning">
          The pool is disabled on this platform. An operator has to set{" "}
          <code>TOKAMAK_CLAUDE_POOL_ENABLED=true</code> and{" "}
          <code>TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY</code> on core before
          any organization can be switched on.
        </p>
      )}

      {settings.platform_enabled && (
        <div className="grid gap-3">
          <label className="flex flex-col gap-1 text-xs">
            <span className="font-medium text-muted-foreground">Priority</span>
            <select
              className={select}
              value={settings.credential_order}
              disabled={busy}
              onChange={(e) => savePolicy({ credential_order: e.target.value as ClaudePoolSettings["credential_order"] })}
              aria-label={`Claude Pool priority for ${org.name}`}
            >
              <option value="pool_first">Pool first, then provider key (default)</option>
              <option value="provider_first">Provider key first, then pool</option>
            </select>
            <span className="text-muted-foreground">
              Whichever comes second is the fallback when the first is exhausted or rejected.
            </span>
          </label>
        </div>
      )}

      {settings.platform_enabled && (
        <>
          <form
            className="flex flex-wrap items-center gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              void addCredential();
            }}
          >
            <input
              className={`${input} min-w-[22rem] flex-1 font-mono`}
              type="password"
              placeholder="Paste the output of: claude setup-token"
              value={token}
              onChange={(e) => setToken(e.target.value)}
              autoComplete="off"
              aria-label={`Setup token for ${org.name}`}
            />
            <input
              className={input}
              placeholder="Alias (optional)"
              value={alias}
              onChange={(e) => setAlias(e.target.value)}
              aria-label="Credential alias"
            />
            <button type="submit" className={btnPrimary} disabled={busy || !token.trim()}>
              Register token
            </button>
          </form>
          <p className="text-xs text-muted-foreground">
            Accepted: a Claude setup-token (<code>sk-ant-oat…</code>) or an Anthropic
            API key (<code>sk-ant-api…</code>). The token is validated with Anthropic,
            encrypted, and never shown again. Claude Code session files are not accepted.
          </p>

          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead>
                <tr className="text-left text-xs uppercase tracking-wide text-muted-foreground">
                  <th className="px-2 py-1">Alias</th>
                  <th className="px-2 py-1">Token</th>
                  <th className="px-2 py-1">Status</th>
                  <th className="px-2 py-1">5h / 7d used</th>
                  <th className="px-2 py-1">Last used</th>
                  <th className="px-2 py-1 text-right">Today</th>
                  <th className="px-2 py-1 text-right">Actions</th>
                </tr>
              </thead>
              <tbody>
                {creds.map((c) => (
                  <tr key={c.id} className="border-t border-border">
                    <td className="px-2 py-1.5">
                      {c.alias || <span className="text-muted-foreground">—</span>}
                      {!c.shared && (
                        <span className="ml-1 rounded-full bg-muted px-2 py-0.5 text-xs" title="Serves only its owner">personal</span>
                      )}
                    </td>
                    <td className="px-2 py-1.5 font-mono text-xs">
                      ****{c.token_hint} <span className="text-muted-foreground">({c.token_type})</span>
                    </td>
                    <td className="px-2 py-1.5">
                      <span className={`rounded-full px-2 py-0.5 text-xs ${STATUS_STYLE[c.status] ?? ""}`}>{c.status}</span>
                      {c.rate_limited_until && new Date(c.rate_limited_until) > new Date() && (
                        <span className="ml-1 text-xs text-warning">rate-limited until {fmtWhen(c.rate_limited_until)}</span>
                      )}
                    </td>
                    <td className="px-2 py-1.5 tabular-nums">
                      {fmtPct(c.util_5h)} / {fmtPct(c.util_7d)}
                    </td>
                    <td className="px-2 py-1.5 text-xs text-muted-foreground">{fmtWhen(c.last_used_at)}</td>
                    <td className="px-2 py-1.5 text-right tabular-nums text-xs">
                      {c.today ? `${c.today.requests} req · $${Number(c.today.cost_usd).toFixed(4)}` : "—"}
                    </td>
                    <td className="px-2 py-1.5">
                      <div className="flex justify-end gap-1">
                        {c.status === "active" && (
                          <button type="button" className={btn} disabled={busy} onClick={() => act(c, "pause")}>Pause</button>
                        )}
                        {(c.status === "paused" || c.status === "invalid") && (
                          <button type="button" className={btn} disabled={busy} onClick={() => act(c, "resume")}>Resume</button>
                        )}
                        {c.status !== "revoked" && (
                          <button type="button" className={btn} disabled={busy} onClick={() => act(c, "revoke")}>Revoke</button>
                        )}
                      </div>
                    </td>
                  </tr>
                ))}
                {creds.length === 0 && (
                  <tr>
                    <td colSpan={7} className="px-2 py-4 text-center text-xs text-muted-foreground">
                      No credentials yet. Register a setup-token above.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </>
      )}

      {notice && <p className="text-xs text-success">{notice}</p>}
      {error && <p className="text-xs text-destructive">{error}</p>}
    </div>
  );
}
