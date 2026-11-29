import { useState } from "react";
import { KeyRound, MoreHorizontal, Plus, RotateCw, Zap } from "lucide-react";
import {
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  toast,
} from "@tokamak/ui";
import { KpiTile, Panel, formatCurrency, formatInt, formatPercent, formatRelative } from "@tokamak/analytics";

import { byokService, type CredentialList, type ProviderCredential } from "@/services/byok-service";
import { errorMessage, runKeyTest } from "./byok-hooks";
import { formatEventTime, kindMeta, statusPill } from "./byok-model";
import { Callout, Cell, DataTable, Pill, ProviderLogo, Row } from "./byok-ui";
import { DeleteKeyDialog } from "./key-dialogs";
import { RoutingCard } from "./routing-card";

export function KeysTab({ data, loading, onAdd, onOpen, onRotate, onChanged, onPrecedenceChanged }: {
  data: CredentialList | undefined;
  loading: boolean;
  onAdd: () => void;
  onOpen: (id: string) => void;
  onRotate: (id: string) => void;
  onChanged: () => void;
  onPrecedenceChanged: () => void;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  const [deleting, setDeleting] = useState<ProviderCredential | null>(null);
  const credentials = data?.credentials ?? [];
  const invalid = credentials.filter((c) => c.status === "invalid");
  const kpis = data?.kpis;
  const settings = data?.settings;

  const setStatus = async (credential: ProviderCredential, status: "active" | "disabled") => {
    setBusy(credential.id);
    try {
      await byokService.updateCredential(credential.id, { status });
      toast.success(`${credential.alias} ${status === "active" ? "enabled" : "disabled"}`);
      onChanged();
    } catch (err) {
      toast.error(errorMessage(err, "The key could not be updated."));
    } finally {
      setBusy(null);
    }
  };
  const test = async (credential: ProviderCredential) => {
    setBusy(credential.id);
    await runKeyTest(credential, onChanged);
    setBusy(null);
  };

  return (
    <>
      {invalid.map((c) => {
        const provider = kindMeta(c.kind).label;
        const noFallback = settings?.precedence === "org_only" || c.pinned || settings?.allow_fallback === false;
        return (
          <Callout
            key={c.id}
            tone="danger"
            data-testid="byok-invalid-alert"
            title={c.last_error_code ? `${c.alias} was disabled after ${c.last_error_code} from ${provider}` : `${c.alias} was disabled — ${provider} rejected the key`}
            actions={
              <>
                <Button size="sm" onClick={() => onRotate(c.id)}><RotateCw aria-hidden /> Rotate key</Button>
                <Button size="sm" variant="outline" onClick={() => onOpen(c.id)}>View events</Button>
              </>
            }
          >
            {c.invalid_reason ? `${c.invalid_reason}. ` : ""}
            {noFallback ? (
              <>Requests for its models fail with 503 until you rotate the key.</>
            ) : kpis && kpis.fallback_requests > 0 ? (
              <>
                {formatInt(kpis.fallback_requests)} {kpis.fallback_requests === 1 ? "request" : "requests"} in the last {kpis.window_days} days fell back to Tokamak and {kpis.fallback_requests === 1 ? "was" : "were"} charged at list price ({formatCurrency(kpis.fallback_charged_usd)}). Rotate the key to re-enable it, or switch routing to <b>Your key only</b> to stop fallback charges.
              </>
            ) : (
              <>Requests fall back to Tokamak at list price. Rotate the key to re-enable it, or switch routing to <b>Your key only</b> to stop fallback charges.</>
            )}
          </Callout>
        );
      })}

      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4" data-testid="byok-kpis">
        <KpiTile
          label="Via your keys"
          loading={!kpis}
          value={kpis ? formatInt(kpis.requests_via_keys) : "—"}
          hint={kpis ? `${formatPercent(kpis.requests_total ? kpis.requests_via_keys / kpis.requests_total : 0)} of requests · ${kpis.window_days} days` : undefined}
          className="border-l-[3px] border-l-[color:var(--palette-blue)]"
        />
        <KpiTile
          label="Internal cost"
          loading={!kpis}
          value={kpis ? formatCurrency(kpis.internal_cost_usd) : "—"}
          hint={kpis ? `at your prices · list value ${formatCurrency(kpis.list_value_usd)}` : undefined}
        />
        <KpiTile
          label="Charged by Tokamak"
          loading={!kpis}
          value={kpis ? formatCurrency(kpis.charged_usd) : "—"}
          hint={settings ? `for your-key traffic · fee ${(settings.fee_bps / 100).toLocaleString("en-US")}%` : "for your-key traffic"}
          className="border-l-[3px] border-l-[color:var(--success)]"
        />
        <KpiTile
          label="Fallback requests"
          loading={!kpis}
          value={kpis ? formatInt(kpis.fallback_requests) : "—"}
          hint={kpis ? `${formatCurrency(kpis.fallback_charged_usd)} charged at list price` : undefined}
          className="border-l-[3px] border-l-[color:var(--warning)]"
        />
      </div>

      <Panel
        title={<span className="inline-flex items-center gap-1.5"><KeyRound className="size-4" aria-hidden />Provider keys</span>}
        description="Tried in order when several keys cover the same model · secrets are write-only"
        actions={<Button size="sm" onClick={onAdd}><Plus aria-hidden /> Add key</Button>}
        bodyClassName="p-0"
      >
        {loading && !data ? (
          <p role="status" className="p-4 text-sm text-muted-foreground">Loading keys…</p>
        ) : (
          <DataTable
            data-testid="byok-keys-table"
            head={[{ label: "Key" }, { label: "Secret" }, { label: "Models" }, { label: "Status" }, { label: "Last used" }, { label: "Last failure" }, { label: <span className="sr-only">Actions</span>, right: true }]}
          >
            {credentials.map((c) => {
              const status = statusPill(c.status);
              const meta = kindMeta(c.kind);
              return (
                <Row key={c.id} onClick={() => onOpen(c.id)} data-testid="byok-key-row">
                  <Cell>
                    <div className="flex items-center gap-3">
                      <ProviderLogo kind={c.kind} />
                      <div className="min-w-0">
                        <div className="flex items-center gap-2 font-medium">
                          <span className="truncate">{c.alias}</span>
                          {c.pinned && <Pill tone="primary">Pinned</Pill>}
                        </div>
                        <div className="truncate text-xs text-muted-foreground">
                          {meta.label}{c.created_by_email ? ` · added by ${c.created_by_email}` : ""}
                        </div>
                      </div>
                    </div>
                  </Cell>
                  <Cell><span className="font-mono text-xs">{c.secret_hint}</span></Cell>
                  <Cell className="whitespace-nowrap">{c.models_enabled} / {c.models_total} <span className="text-xs text-muted-foreground">models</span></Cell>
                  <Cell><Pill tone={status.tone} dot>{status.label}</Pill></Cell>
                  <Cell className="whitespace-nowrap">
                    <div>{c.last_used_at ? formatRelative(c.last_used_at) : "Never"}</div>
                    <div className="text-xs text-muted-foreground">{formatInt(c.requests_7d)} req · 7d</div>
                  </Cell>
                  <Cell className="whitespace-nowrap">
                    {c.last_error_code ? (
                      <>
                        <div className="text-xs font-medium text-destructive">{c.last_error_code}</div>
                        <div className="text-xs text-muted-foreground">{formatEventTime(c.last_error_at)}</div>
                      </>
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </Cell>
                  <Cell right>
                    {/* Row actions must not also open the detail sheet. */}
                    <div className="flex items-center justify-end gap-2" onClick={(e) => e.stopPropagation()}>
                      {c.status === "invalid" ? (
                        <Button size="sm" onClick={() => onRotate(c.id)} data-testid="byok-rotate"><RotateCw aria-hidden /> Rotate key</Button>
                      ) : (
                        <Button size="sm" variant="outline" disabled={busy === c.id} onClick={() => void test(c)} data-testid="byok-test"><Zap aria-hidden /> Test</Button>
                      )}
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button size="icon-sm" variant="ghost" aria-label={`More actions for ${c.alias}`}><MoreHorizontal aria-hidden /></Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <DropdownMenuItem onSelect={() => onOpen(c.id)}>View details</DropdownMenuItem>
                          <DropdownMenuItem onSelect={() => onRotate(c.id)}>Rotate key</DropdownMenuItem>
                          {c.status === "active" ? (
                            <DropdownMenuItem disabled={busy === c.id} onSelect={() => void setStatus(c, "disabled")}>Disable</DropdownMenuItem>
                          ) : c.status === "disabled" ? (
                            <DropdownMenuItem disabled={busy === c.id} onSelect={() => void setStatus(c, "active")}>Enable</DropdownMenuItem>
                          ) : null}
                          <DropdownMenuSeparator />
                          <DropdownMenuItem className="text-destructive" onSelect={() => setDeleting(c)}>Delete</DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </div>
                  </Cell>
                </Row>
              );
            })}
          </DataTable>
        )}
      </Panel>

      {settings && <RoutingCard settings={settings} onChanged={onPrecedenceChanged} />}

      <DeleteKeyDialog
        credential={deleting}
        onOpenChange={(open) => !open && setDeleting(null)}
        onDeleted={() => {
          setDeleting(null);
          onChanged();
        }}
      />
    </>
  );
}
