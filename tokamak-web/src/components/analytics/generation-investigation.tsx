import { useEffect, useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Button, Input, Label } from "@tokamak/ui";
import type { Generation } from "@tokamak/analytics";
import {
  generationEvidenceService,
  type GenerationEvidence,
} from "@/services/generation-evidence-service";

type Identity = { userId: string; organizationId: number };

function EvidenceFields({ evidence }: { evidence: GenerationEvidence }) {
  const money = (value?: string) =>
    value === undefined
      ? "Not recorded"
      : `${value} ${evidence.currency || "(currency not recorded)"}`;
  const fields: [string, string | undefined][] = [
    ["Execution ID", evidence.id],
    ["Client correlation", evidence.client_request_id],
    ["Attempt state", evidence.attempt_state],
    ["Settlement status", evidence.billing_status],
    ["Customer charge", money(evidence.total_cost)],
    ["Rated usage cost", money(evidence.rated_cost)],
    ["Authorization ceiling", money(evidence.authorized_amount)],
    ["Settlement resolution", evidence.resolution],
    ["Billing mode at admission", evidence.billing_mode],
    ["Admission kind", evidence.admission_kind],
    ["Frozen pricing version", evidence.pricing_version],
    ["Frozen settlement policy", evidence.settlement_policy_version],
    ["Requested model", evidence.model],
    ["Upstream model", evidence.upstream_model],
    ["Serving provider", evidence.serving_provider || evidence.provider_name],
    ["Provider request ID", evidence.provider_request_id],
    ["Created at", evidence.created_at],
    ["First provider contact", evidence.provider_first_contact_at],
    ["Settled at", evidence.settled_at],
  ];
  return (
    <div className="space-y-3">
      <dl className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
        {fields.map(([label, value]) => (
          <div key={label} className="min-w-0">
            <dt className="text-xs text-muted-foreground">{label}</dt>
            <dd className="mt-1 select-text break-words text-sm [overflow-wrap:anywhere]">
              {value || "Not recorded"}
            </dd>
          </div>
        ))}
      </dl>
      <p className="text-xs leading-relaxed text-muted-foreground">
        The authorization ceiling is not a charge. Settlement status is separate
        from HTTP success and from a reported business outcome. These versions
        describe billing policy at admission; historical usage-limit decisions
        and intermediate provider retries are not included in this record.
      </p>
    </div>
  );
}

export function RequestEvidence({
  row,
  identity,
}: {
  row: Generation;
  identity: Identity;
}) {
  const service = useMemo(
    () =>
      generationEvidenceService({
        userId: identity.userId,
        organizationId: identity.organizationId,
      }),
    [identity.userId, identity.organizationId],
  );
  const [retry, setRetry] = useState(0);
  const [result, setResult] = useState<{
    key: string;
    data?: GenerationEvidence;
    error?: string;
  } | null>(null);
  const key = `${identity.userId}:${identity.organizationId}:${row.execution_id}:${retry}`;
  useEffect(() => {
    if (!row.execution_id) return;
    const controller = new AbortController();
    void service
      .byExecution(row.execution_id, controller.signal)
      .then((data) => {
        if (!controller.signal.aborted) setResult({ key, data });
      })
      .catch((error: unknown) => {
        if (!controller.signal.aborted)
          setResult({
            key,
            error:
              error instanceof Error ? error.message : "Evidence unavailable.",
          });
      });
    return () => controller.abort();
  }, [service, row.execution_id, key]);
  const current = result?.key === key ? result : null;
  return (
    <section
      aria-label="Generation evidence"
      className="space-y-4 border-t p-4"
    >
      <h3 className="font-medium">Recorded attempt & settlement</h3>
      {!row.execution_id ? (
        <p className="text-sm text-muted-foreground">
          No canonical execution ID was recorded. This row cannot be joined to
          generation evidence.
        </p>
      ) : current?.error ? (
        <p role="alert" className="text-sm">
          {current.error}{" "}
          <Button variant="link" onClick={() => setRetry((n) => n + 1)}>
            Retry evidence
          </Button>
        </p>
      ) : current?.data ? (
        <EvidenceFields evidence={current.data} />
      ) : (
        <p role="status" className="text-sm">
          Loading generation evidence…
        </p>
      )}
    </section>
  );
}

export function GenerationInvestigation({
  identity,
  organizationName,
  initialExecutionId,
}: {
  identity: Identity;
  organizationName: string;
  initialExecutionId?: string;
}) {
  const [mode, setMode] = useState<"execution" | "correlation">("execution");
  const [input, setInput] = useState(initialExecutionId ?? "");
  const [query, setQuery] = useState<{
    mode: "execution" | "correlation";
    value: string;
    sequence: number;
  } | null>(initialExecutionId ? { mode: "execution", value: initialExecutionId, sequence: 0 } : null);
  const [result, setResult] = useState<{
    query: typeof query;
    rows?: GenerationEvidence[];
    more?: boolean;
    error?: string;
  } | null>(null);
  const service = useMemo(
    () =>
      generationEvidenceService({
        userId: identity.userId,
        organizationId: identity.organizationId,
      }),
    [identity.userId, identity.organizationId],
  );
  useEffect(() => {
    if (!query) return;
    const controller = new AbortController();
    const promise =
      query.mode === "execution"
        ? service
            .byExecution(query.value, controller.signal)
            .then((row) => ({ data: [row], hasMore: false }))
        : service.byCorrelation(query.value, controller.signal);
    void promise
      .then(({ data, hasMore }) => {
        if (!controller.signal.aborted)
          setResult({ query, rows: data, more: hasMore });
      })
      .catch((error: unknown) => {
        if (!controller.signal.aborted)
          setResult({
            query,
            error:
              error instanceof Error ? error.message : "Lookup unavailable.",
          });
      });
    return () => controller.abort();
  }, [service, query]);
  const current = result?.query === query ? result : null;
  const pending = query !== null && !current;
  return (
    <details
      className="mb-5 rounded-lg border p-4"
      data-testid="generation-lookup"
      open={initialExecutionId ? true : undefined}
    >
      <summary className="cursor-pointer text-sm font-medium">
        Find an execution or related attempts
      </summary>
      <p className="my-3 text-sm text-muted-foreground">
        Search recorded evidence across {organizationName}. This lookup uses the
        current organization, independently of the date, member, team, and model
        filters above.
      </p>
      <form
        className="flex flex-wrap items-end gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (!pending)
            setQuery({
              mode,
              value: input.trim(),
              sequence: (query?.sequence ?? 0) + 1,
            });
        }}
      >
        <div>
          <Label htmlFor="evidence-kind">Find by</Label>
          <select
            id="evidence-kind"
            className="mt-2 block h-10 rounded-md border bg-background px-3 text-sm"
            value={mode}
            onChange={(e) => setMode(e.target.value as typeof mode)}
          >
            <option value="execution">Execution ID</option>
            <option value="correlation">Client request ID</option>
          </select>
        </div>
        <div className="min-w-0 basis-64 flex-1">
          <Label htmlFor="evidence-id">
            {mode === "execution" ? "Execution ID" : "Client request ID"}
          </Label>
          <Input
            id="evidence-id"
            className="mt-2 h-10"
            value={input}
            onChange={(e) => setInput(e.target.value)}
            placeholder={
              mode === "execution"
                ? "UUID from the inference response"
                : "Correlation ID supplied by your application"
            }
            required
            maxLength={1024}
          />
        </div>
        <Button type="submit" disabled={pending || !input.trim()}>
          {pending ? "Searching…" : "Find evidence"}
        </Button>
      </form>
      {current?.error && (
        <p role="alert" className="mt-4 text-sm">
          {current.error} Submit the lookup again to retry.
        </p>
      )}
      {current?.rows && (
        <div className="mt-5 space-y-4">
          <p role="status" className="text-sm">
            {current.rows.length} recorded generation(s) found for{" "}
            {query?.mode === "execution" ? "execution" : "client request"} ID{" "}
            <span className="break-all font-mono">{query?.value}</span>.
          </p>
          {query?.mode === "correlation" && (
            <p className="text-sm text-muted-foreground">
              A shared client request ID does not prove these are retries or a
              complete workflow. Caller correlation can be reused; this endpoint
              lists retained billing-attempt records, newest first.
            </p>
          )}
          {current.more && (
            <p role="status" className="text-sm">
              Showing the newest 50 matches. More may exist; this API does not
              provide pagination. The list is not a total attempt count.
            </p>
          )}
          {current.rows.map((row) => (
            <details
              key={row.id}
              className="rounded-lg border p-4"
              open={query?.mode === "execution"}
            >
              <summary className="cursor-pointer break-all text-sm font-medium">
                {row.model || "Generation"} · {row.billing_status} · {row.id}
              </summary>
              <div className="mt-4">
                <EvidenceFields evidence={row} />
              </div>
            </details>
          ))}
        </div>
      )}
      <p className="mt-4 text-xs text-muted-foreground">
        For present-day request limits,{" "}
        <Link to="/admin/organization/limits" className="underline">
          review current budgets & limits
        </Link>
        . Current settings do not establish which limits applied to a past
        request.
      </p>
    </details>
  );
}
